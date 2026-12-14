package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	turntf "github.com/tursom/turntf-go"
	"google.golang.org/protobuf/proto"

	"github.com/tursom/turntf-speaker/internal/tunnelpb"
)

const (
	TunnelProtocolVersion = "tunnel-v1alpha1"
	AssociationIDSize     = 16
	udpPendingDatagrams   = 64
)

// PacketMagic matches github.com/tursom/turntf-port-forward/internal/portforward.packetMagic.
var PacketMagic = []byte{0x00, 'T', 'P', 'F', 0x01}

// UDPRelayConfig configures a tunnel-v1alpha1 UDP association over SignalingBus.
type UDPRelayConfig struct {
	ServerUser       turntf.UserRef
	RemoteRule       string
	LocalListenAddr  string // optional, e.g. "127.0.0.1:15002"
	HandshakeTimeout time.Duration
	UDPIdleTimeout   time.Duration
}

// UDPRelay implements the client side of turntf-port-forward's tunnel-v1alpha1 UDP protocol
// over a shared SignalingBus (/ws/realtime).
type UDPRelay struct {
	bus    *SignalingBus
	cfg    UDPRelayConfig
	logger Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu              sync.Mutex
	active          *udpAssociation
	nextOpenAllowed time.Time

	listener   *net.UDPConn
	lastLocal  atomic.Pointer[net.UDPAddr]
	bytesSent  atomic.Uint64
	pktsSent   atomic.Uint64
	pktsDrop   atomic.Uint64
	openCount  atomic.Uint64
	assocState atomic.Value // string: "idle", "opening", "open"
}

type udpAssociation struct {
	relay   *UDPRelay
	id      []byte
	idKey   string
	session turntf.SessionRef
	queue   chan []byte
	opened  chan *tunnelpb.OpenResponse
	closed  chan struct{}
	last    atomic.Int64
	once    sync.Once
}

func NewUDPRelay(bus *SignalingBus, cfg UDPRelayConfig, logger Logger) *UDPRelay {
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.UDPIdleTimeout <= 0 {
		cfg.UDPIdleTimeout = 2 * time.Minute
	}
	r := &UDPRelay{
		bus:    bus,
		cfg:    cfg,
		logger: logger,
	}
	r.assocState.Store("idle")
	bus.RegisterPrefix(PacketMagic, r.handlePacket)
	bus.OnDisconnect(func(context.Context, error) {
		r.invalidateActive("disconnect", false)
	})
	bus.OnLogin(func(context.Context, turntf.LoginInfo) {
		// SessionRef changes on reconnect, so reset any prior association bound to an old session.
		r.mu.Lock()
		r.nextOpenAllowed = time.Time{}
		r.mu.Unlock()
		r.invalidateActive("relogin", false)
	})
	return r
}

func (r *UDPRelay) Start(ctx context.Context) error {
	r.ctx, r.cancel = context.WithCancel(ctx)
	if r.cfg.LocalListenAddr != "" {
		addr, err := net.ResolveUDPAddr("udp", r.cfg.LocalListenAddr)
		if err != nil {
			return fmt.Errorf("resolve relay udp listen %q: %w", r.cfg.LocalListenAddr, err)
		}
		conn, err := net.ListenUDP("udp", addr)
		if err != nil {
			return fmt.Errorf("listen relay udp %q: %w", r.cfg.LocalListenAddr, err)
		}
		r.listener = conn
		r.wg.Add(1)
		go r.runLocalListener()
	}
	return nil
}

func (r *UDPRelay) Close() {
	if r.cancel != nil {
		r.cancel()
	}
	if r.listener != nil {
		_ = r.listener.Close()
	}
	r.invalidateActive("shutdown", false)
	r.wg.Wait()
}

// LocalAddr returns the bound local relay UDP address if LocalListenAddr was configured.
func (r *UDPRelay) LocalAddr() string {
	if r.listener == nil {
		return ""
	}
	return r.listener.LocalAddr().String()
}

// Stats returns relay traffic and association state for status reporting.
func (r *UDPRelay) Stats() (state string, pktsSent, bytesSent, pktsDropped, opens uint64) {
	if v, ok := r.assocState.Load().(string); ok {
		state = v
	} else {
		state = "idle"
	}
	return state, r.pktsSent.Load(), r.bytesSent.Load(), r.pktsDrop.Load(), r.openCount.Load()
}

// Send forwards one UDP datagram through the turntf port-forward association.
// If no association is currently active, it lazily opens one.
func (r *UDPRelay) Send(payload []byte) error {
	if r.ctx != nil && r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	assoc, err := r.ensureAssociation()
	if err != nil {
		r.pktsDrop.Add(1)
		return err
	}
	assoc.touch()
	copied := append([]byte(nil), payload...)
	select {
	case assoc.queue <- copied:
		return nil
	default:
		// Keep the newest audio datagrams when relay is opening or recovering.
		select {
		case <-assoc.queue:
		default:
		}
		select {
		case assoc.queue <- copied:
			r.pktsDrop.Add(1)
			return nil
		default:
			r.pktsDrop.Add(1)
			return errors.New("relay association queue full")
		}
	}
}

// Refresh re-verifies an active open relay association by sending an idempotent
// OpenRequest with the current association ID so a peer that reconnected across
// networks can recreate its UDP association immediately without interrupting audio.
func (r *UDPRelay) Refresh() {
	if r.ctx != nil && r.ctx.Err() != nil {
		return
	}
	if state, _, _, _, _ := r.Stats(); state != "open" {
		return
	}
	r.mu.Lock()
	assoc := r.active
	r.mu.Unlock()
	if assoc == nil {
		return
	}
	select {
	case <-assoc.closed:
		return
	default:
	}
	req := newOpenRequest(r.cfg.RemoteRule, tunnelpb.Network_NETWORK_UDP, toProtoSessionRef(assoc.session), assoc.id)
	if err := assoc.sendEnvelope(req, turntf.DeliveryModeRouteRetry); err != nil && r.logger != nil {
		r.logger.Printf("relay refresh open failed: %v", err)
	}
}

func (r *UDPRelay) runLocalListener() {
	defer r.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, src, err := r.listener.ReadFromUDP(buf)
		if err != nil {
			if r.ctx.Err() == nil && r.logger != nil {
				r.logger.Printf("relay local UDP listener error: %v", err)
			}
			return
		}
		r.lastLocal.Store(cloneUDPAddr(src))
		_ = r.Send(buf[:n])
	}
}

func (r *UDPRelay) ensureAssociation() (*udpAssociation, error) {
	r.mu.Lock()
	if r.active != nil {
		select {
		case <-r.active.closed:
			r.active = nil
		default:
			assoc := r.active
			r.mu.Unlock()
			return assoc, nil
		}
	}
	if !r.nextOpenAllowed.IsZero() && time.Now().Before(r.nextOpenAllowed) {
		r.mu.Unlock()
		return nil, errors.New("relay open cooling down after failure")
	}
	login, ok := r.bus.CurrentLogin()
	if !ok || !login.SessionRef.Valid() {
		r.mu.Unlock()
		return nil, errors.New("turntf session is not logged in")
	}
	id := make([]byte, AssociationIDSize)
	if _, err := rand.Read(id); err != nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("generate association id: %w", err)
	}
	assoc := &udpAssociation{
		relay:   r,
		id:      id,
		idKey:   string(id),
		session: login.SessionRef,
		queue:   make(chan []byte, udpPendingDatagrams),
		opened:  make(chan *tunnelpb.OpenResponse, 1),
		closed:  make(chan struct{}),
	}
	assoc.touch()
	r.active = assoc
	r.assocState.Store("opening")
	r.openCount.Add(1)
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		assoc.run()
	}()
	return assoc, nil
}

func (r *UDPRelay) setOpenCooldown(d time.Duration) {
	r.mu.Lock()
	r.nextOpenAllowed = time.Now().Add(d)
	r.mu.Unlock()
}

func (r *UDPRelay) invalidateActive(code string, notify bool) {
	r.mu.Lock()
	assoc := r.active
	r.mu.Unlock()
	if assoc != nil {
		assoc.close(notify, code)
	}
}

func (r *UDPRelay) handlePacket(_ context.Context, pkt turntf.Packet) {
	env, err := DecodePacketFrame(pkt.Body)
	if err != nil || len(env.GetAssociationId()) != AssociationIDSize {
		return
	}
	if pkt.Sender != r.cfg.ServerUser {
		return
	}
	idKey := string(env.GetAssociationId())
	r.mu.Lock()
	assoc := r.active
	if assoc == nil || assoc.idKey != idKey {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	if resp := env.GetOpenResponse(); resp != nil {
		select {
		case assoc.opened <- resp:
		default:
		}
		return
	}
	if data := env.GetData(); data != nil {
		assoc.touch()
		if r.listener != nil {
			if dst := r.lastLocal.Load(); dst != nil {
				_, _ = r.listener.WriteToUDP(data.GetPayload(), dst)
			}
		}
		return
	}
	if env.GetClose() != nil {
		assoc.close(false, "remote_close")
	}
}

func (a *udpAssociation) run() {
	req := newOpenRequest(a.relay.cfg.RemoteRule, tunnelpb.Network_NETWORK_UDP, toProtoSessionRef(a.session), a.id)
	deadline := time.NewTimer(a.relay.cfg.HandshakeTimeout)
	retry := time.NewTicker(300 * time.Millisecond)
	defer deadline.Stop()
	defer retry.Stop()

	if err := a.sendEnvelope(req, turntf.DeliveryModeRouteRetry); err != nil {
		if a.relay.logger != nil {
			a.relay.logger.Printf("relay open send failed: %v", err)
		}
		a.relay.setOpenCooldown(500 * time.Millisecond)
		a.close(false, "open_failed")
		return
	}

	for {
		select {
		case resp := <-a.opened:
			if !resp.GetAccepted() {
				if a.relay.logger != nil {
					a.relay.logger.Printf("relay rule %q rejected (%s: %s)", a.relay.cfg.RemoteRule, resp.GetCode(), resp.GetMessage())
				}
				a.relay.setOpenCooldown(500 * time.Millisecond)
				a.close(false, resp.GetCode())
				return
			}
			a.relay.assocState.Store("open")
			goto opened
		case <-retry.C:
			if err := a.sendEnvelope(req, turntf.DeliveryModeRouteRetry); err != nil {
				a.relay.setOpenCooldown(500 * time.Millisecond)
				a.close(false, "open_failed")
				return
			}
		case <-deadline.C:
			if a.relay.logger != nil {
				a.relay.logger.Printf("relay rule %q open timeout", a.relay.cfg.RemoteRule)
			}
			a.relay.setOpenCooldown(500 * time.Millisecond)
			a.close(false, "open_timeout")
			return
		case <-a.closed:
			return
		case <-a.relay.ctx.Done():
			a.close(false, "shutdown")
			return
		}
	}

opened:
	idle := time.NewTicker(time.Second)
	defer idle.Stop()
	for {
		select {
		case resp := <-a.opened:
			if !resp.GetAccepted() {
				if a.relay.logger != nil {
					a.relay.logger.Printf("relay rule %q rejected on refresh (%s: %s)", a.relay.cfg.RemoteRule, resp.GetCode(), resp.GetMessage())
				}
				a.close(false, resp.GetCode())
				return
			}
		case payload := <-a.queue:
			if err := a.sendEnvelope(newDataEnvelope(payload, a.id), turntf.DeliveryModeBestEffort); err != nil {
				if a.relay.logger != nil {
					a.relay.logger.Printf("relay data send failed: %v", err)
				}
				a.close(false, "send_failed")
				return
			}
			a.relay.pktsSent.Add(1)
			a.relay.bytesSent.Add(uint64(len(payload)))
		case <-idle.C:
			if time.Since(time.Unix(0, a.last.Load())) >= a.relay.cfg.UDPIdleTimeout {
				a.close(true, "idle_timeout")
				return
			}
		case <-a.closed:
			return
		case <-a.relay.ctx.Done():
			a.close(false, "shutdown")
			return
		}
	}
}

func (a *udpAssociation) sendEnvelope(env *tunnelpb.TunnelEnvelope, mode turntf.DeliveryMode) error {
	env.SourceSession = toProtoSessionRef(a.session)
	frame, err := EncodePacketFrame(env)
	if err != nil {
		return err
	}
	ctx := a.relay.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	_, err = a.relay.bus.SendPacket(ctx, turntf.SendPacketInput{
		Target:       a.relay.cfg.ServerUser,
		DeliveryMode: mode,
		Body:         frame,
	})
	return err
}

func (a *udpAssociation) touch() {
	a.last.Store(time.Now().UnixNano())
}

func (a *udpAssociation) close(notify bool, code string) {
	a.once.Do(func() {
		a.relay.mu.Lock()
		if a.relay.active == a {
			a.relay.active = nil
			a.relay.assocState.Store("idle")
		}
		a.relay.mu.Unlock()
		if notify && a.relay.ctx != nil && a.relay.ctx.Err() == nil {
			_ = a.sendEnvelope(newCloseEnvelope(code, a.id), turntf.DeliveryModeRouteRetry)
		}
		close(a.closed)
	})
}

func EncodePacketFrame(env *tunnelpb.TunnelEnvelope) ([]byte, error) {
	if err := validateEnvelope(env); err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, len(PacketMagic)+len(payload))
	frame = append(frame, PacketMagic...)
	frame = append(frame, payload...)
	return frame, nil
}

func DecodePacketFrame(data []byte) (*tunnelpb.TunnelEnvelope, error) {
	if len(data) <= len(PacketMagic) || !bytes.Equal(data[:len(PacketMagic)], PacketMagic) {
		return nil, errors.New("packet is not a port-forward frame")
	}
	var env tunnelpb.TunnelEnvelope
	if err := proto.Unmarshal(data[len(PacketMagic):], &env); err != nil {
		return nil, fmt.Errorf("decode tunnel frame: %w", err)
	}
	if err := validateEnvelope(&env); err != nil {
		return nil, err
	}
	return &env, nil
}

func validateEnvelope(env *tunnelpb.TunnelEnvelope) error {
	if env == nil {
		return errors.New("tunnel envelope is nil")
	}
	if env.GetProtocolVersion() != TunnelProtocolVersion {
		return fmt.Errorf("unsupported tunnel protocol version %q", env.GetProtocolVersion())
	}
	if env.GetBody() == nil {
		return errors.New("tunnel envelope body is required")
	}
	return nil
}

func newOpenRequest(rule string, network tunnelpb.Network, session *tunnelpb.SessionRef, associationID []byte) *tunnelpb.TunnelEnvelope {
	return &tunnelpb.TunnelEnvelope{
		ProtocolVersion: TunnelProtocolVersion,
		AssociationId:   append([]byte(nil), associationID...),
		SourceSession:   cloneProtoSessionRef(session),
		Body: &tunnelpb.TunnelEnvelope_OpenRequest{
			OpenRequest: &tunnelpb.OpenRequest{
				Rule:          rule,
				Network:       network,
				SourceSession: cloneProtoSessionRef(session),
			},
		},
	}
}

func newDataEnvelope(payload, associationID []byte) *tunnelpb.TunnelEnvelope {
	return &tunnelpb.TunnelEnvelope{
		ProtocolVersion: TunnelProtocolVersion,
		AssociationId:   append([]byte(nil), associationID...),
		Body: &tunnelpb.TunnelEnvelope_Data{
			Data: &tunnelpb.Data{Payload: append([]byte(nil), payload...)},
		},
	}
}

func newCloseEnvelope(code string, associationID []byte) *tunnelpb.TunnelEnvelope {
	return &tunnelpb.TunnelEnvelope{
		ProtocolVersion: TunnelProtocolVersion,
		AssociationId:   append([]byte(nil), associationID...),
		Body: &tunnelpb.TunnelEnvelope_Close{
			Close: &tunnelpb.Close{Code: code},
		},
	}
}

func toProtoSessionRef(s turntf.SessionRef) *tunnelpb.SessionRef {
	return &tunnelpb.SessionRef{ServingNodeId: s.ServingNodeID, SessionId: s.SessionID}
}

func cloneProtoSessionRef(s *tunnelpb.SessionRef) *tunnelpb.SessionRef {
	if s == nil {
		return nil
	}
	return &tunnelpb.SessionRef{ServingNodeId: s.GetServingNodeId(), SessionId: s.GetSessionId()}
}

func cloneUDPAddr(addr *net.UDPAddr) *net.UDPAddr {
	if addr == nil {
		return nil
	}
	return &net.UDPAddr{IP: append(net.IP(nil), addr.IP...), Port: addr.Port, Zone: addr.Zone}
}
