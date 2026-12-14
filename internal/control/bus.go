package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/config"
)

const (
	defaultClusterAttemptTimeout = 5 * time.Second
	defaultInitialBackoff        = time.Second
	defaultMaxBackoff            = 30 * time.Second
)

// Logger is the minimal logging interface shared by control components.
type Logger interface {
	Printf(format string, args ...any)
}

// PacketClient abstracts the subset of *turntf.Client used by the bus and relay.
// Using an interface allows deterministic unit tests without live WebSocket servers.
type PacketClient interface {
	Connect(ctx context.Context) error
	Close() error
	CurrentLogin() (turntf.LoginInfo, bool)
	SendPacket(ctx context.Context, input turntf.SendPacketInput) (turntf.RelayAccepted, error)
}

// ClientFactory builds a PacketClient bound to one cluster endpoint URL and handler.
type ClientFactory func(baseURL string, handler turntf.Handler) (PacketClient, error)

// JSONHandler handles typed JSON control-plane packets arriving on /ws/realtime.
type JSONHandler func(ctx context.Context, pkt turntf.Packet, raw []byte)

// BinaryHandler handles binary packets matching a registered prefix (e.g. TPF magic).
type BinaryHandler func(ctx context.Context, pkt turntf.Packet)

// LoginObserver is notified whenever turntf authenticates (initial connect and reconnects).
type LoginObserver func(ctx context.Context, info turntf.LoginInfo)

// DisconnectObserver is notified when the turntf WebSocket disconnects.
type DisconnectObserver func(ctx context.Context, err error)

// SignalingBus manages a shared turntf /ws/realtime session across one or more
// cluster base_url endpoints and multiplexes JSON control-plane messages and binary tunnel frames.
type SignalingBus struct {
	mu          sync.RWMutex
	client      PacketClient
	baseURLs    []string
	activeURL   string
	factory     ClientFactory
	attemptTTL  time.Duration
	initBackoff time.Duration
	maxBackoff  time.Duration
	logger      Logger
	jsonRoutes  map[string][]JSONHandler
	prefixRoute []prefixEntry
	onLogin     []LoginObserver
	onDisconn   []DisconnectObserver
	onNetChange []func(context.Context)

	connected   atomic.Bool
	busClosed   atomic.Bool
	loginCount  atomic.Uint64
	lastErrMu   sync.RWMutex
	lastErrText string

	runMu       sync.Mutex
	runCtx      context.Context
	runCancel   context.CancelFunc
	closed      bool
	started     bool
	firstCh     chan error
	firstOnce   sync.Once
	superDone   chan struct{}
	netChangeCh chan struct{}
	watchNet    bool
}

type prefixEntry struct {
	prefix  []byte
	handler BinaryHandler
}

// NewSignalingBus creates a bus backed by real turntf.Client (/ws/realtime) instances
// with automatic failover across all configured cluster base_url endpoints.
func NewSignalingBus(cfg config.TurntfConfig, logger Logger) (*SignalingBus, error) {
	urls := normalizeURLs(cfg.BaseURLs)
	if len(urls) == 0 {
		return nil, errors.New("turntf.base_url is required")
	}
	creds, err := cfg.Credentials.ToTurntf()
	if err != nil {
		return nil, err
	}

	attemptTTL := cfg.RequestTimeout.Duration
	if attemptTTL <= 0 {
		attemptTTL = config.DefaultRequestTimeout
	}
	if len(urls) > 1 && attemptTTL > defaultClusterAttemptTimeout {
		attemptTTL = defaultClusterAttemptTimeout
	}

	factory := func(baseURL string, handler turntf.Handler) (PacketClient, error) {
		return turntf.NewClient(turntf.Config{
			BaseURL:        baseURL,
			Credentials:    creds,
			CursorStore:    turntf.NewMemoryCursorStore(),
			Handler:        handler,
			Logger:         logger,
			RequestTimeout: cfg.RequestTimeout.Duration,
			PingInterval:   cfg.PingInterval.Duration,
			TransientOnly:  true,
			RealtimeStream: true,
		})
	}

	bus, err := NewSignalingBusWithFactory(urls, factory, attemptTTL, logger)
	if err != nil {
		return nil, err
	}
	bus.watchNet = true
	return bus, nil
}

// NewSignalingBusWithFactory constructs a SignalingBus using a custom cluster ClientFactory.
func NewSignalingBusWithFactory(baseURLs []string, factory ClientFactory, attemptTimeout time.Duration, logger Logger) (*SignalingBus, error) {
	urls := normalizeURLs(baseURLs)
	if len(urls) == 0 {
		return nil, errors.New("at least one base URL is required")
	}
	if factory == nil {
		return nil, errors.New("client factory is required")
	}
	if attemptTimeout <= 0 {
		attemptTimeout = defaultClusterAttemptTimeout
	}
	return &SignalingBus{
		baseURLs:    urls,
		activeURL:   urls[0],
		factory:     factory,
		attemptTTL:  attemptTimeout,
		initBackoff: defaultInitialBackoff,
		maxBackoff:  defaultMaxBackoff,
		logger:      logger,
		jsonRoutes:  make(map[string][]JSONHandler),
		netChangeCh: make(chan struct{}, 1),
	}, nil
}

// NewSignalingBusWithClient constructs a SignalingBus with an injectable PacketClient (for tests).
func NewSignalingBusWithClient(client PacketClient, logger Logger) *SignalingBus {
	return &SignalingBus{
		client:      client,
		logger:      logger,
		jsonRoutes:  make(map[string][]JSONHandler),
		netChangeCh: make(chan struct{}, 1),
	}
}

func (b *SignalingBus) SetClient(client PacketClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.client = client
}

// BaseURLs returns a copy of the configured cluster endpoints.
func (b *SignalingBus) BaseURLs() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]string(nil), b.baseURLs...)
}

// ActiveBaseURL returns the currently active (or primary) cluster endpoint URL.
func (b *SignalingBus) ActiveBaseURL() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.activeURL
}

// Handler returns a turntf.Handler wired to this SignalingBus.
func (b *SignalingBus) Handler() turntf.Handler {
	return &busHandler{bus: b}
}

// RegisterJSON registers a callback for JSON control packets with the given "type" field.
func (b *SignalingBus) RegisterJSON(msgType string, h JSONHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.jsonRoutes[msgType] = append(b.jsonRoutes[msgType], h)
}

// RegisterPrefix registers a callback for binary packets starting with prefix.
func (b *SignalingBus) RegisterPrefix(prefix []byte, h BinaryHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prefixRoute = append(b.prefixRoute, prefixEntry{
		prefix:  append([]byte(nil), prefix...),
		handler: h,
	})
}

// OnLogin subscribes to login/reconnect notifications.
func (b *SignalingBus) OnLogin(obs LoginObserver) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onLogin = append(b.onLogin, obs)
}

// OnDisconnect subscribes to disconnect notifications.
func (b *SignalingBus) OnDisconnect(obs DisconnectObserver) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onDisconn = append(b.onDisconn, obs)
}

// OnNetworkChange subscribes to local network/interface change notifications.
func (b *SignalingBus) OnNetworkChange(fn func(context.Context)) {
	if fn == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onNetChange = append(b.onNetChange, fn)
}

// NotifyNetworkChange wakes reconnect/liveness loops immediately when local Wi-Fi or
// routing state changes and notifies registered network-change observers.
func (b *SignalingBus) NotifyNetworkChange() {
	if b.busClosed.Load() {
		return
	}
	if b.netChangeCh != nil {
		select {
		case b.netChangeCh <- struct{}{}:
		default:
		}
	}

	b.mu.RLock()
	observers := make([]func(context.Context), len(b.onNetChange))
	copy(observers, b.onNetChange)
	b.mu.RUnlock()

	ctx := b.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	for _, fn := range observers {
		go fn(ctx)
	}
}

func (b *SignalingBus) Connect(ctx context.Context) error {
	b.mu.RLock()
	hasFactory := b.factory != nil && len(b.baseURLs) > 0
	singleClient := b.client
	b.mu.RUnlock()

	if !hasFactory {
		if singleClient == nil {
			return fmt.Errorf("signaling client is nil")
		}
		return singleClient.Connect(ctx)
	}

	b.runMu.Lock()
	if b.closed {
		b.runMu.Unlock()
		return errors.New("signaling bus is closed")
	}
	if !b.started {
		b.started = true
		b.runCtx, b.runCancel = context.WithCancel(context.Background())
		b.firstCh = make(chan error, 1)
		b.superDone = make(chan struct{})
		go b.supervisorLoop()
	}
	firstCh := b.firstCh
	b.runMu.Unlock()

	select {
	case err := <-firstCh:
		return err
	case <-ctx.Done():
		if last := b.LastError(); last != "" {
			return fmt.Errorf("%w (last error: %s)", ctx.Err(), last)
		}
		return ctx.Err()
	}
}

func (b *SignalingBus) Close() error {
	b.busClosed.Store(true)
	b.runMu.Lock()
	b.closed = true
	cancel := b.runCancel
	started := b.started
	superDone := b.superDone
	b.runMu.Unlock()

	if cancel != nil {
		cancel()
	}

	b.mu.Lock()
	c := b.client
	b.client = nil
	b.mu.Unlock()
	b.connected.Store(false)

	var err error
	if c != nil {
		err = c.Close()
	}
	if started && superDone != nil {
		<-superDone
	}
	return err
}

func (b *SignalingBus) CurrentLogin() (turntf.LoginInfo, bool) {
	b.mu.RLock()
	c := b.client
	b.mu.RUnlock()
	if c == nil {
		return turntf.LoginInfo{}, false
	}
	return c.CurrentLogin()
}

func (b *SignalingBus) Connected() bool {
	return b.connected.Load()
}

func (b *SignalingBus) LoginCount() uint64 {
	return b.loginCount.Load()
}

func (b *SignalingBus) LastError() string {
	b.lastErrMu.RLock()
	defer b.lastErrMu.RUnlock()
	return b.lastErrText
}

func (b *SignalingBus) SendPacket(ctx context.Context, input turntf.SendPacketInput) (turntf.RelayAccepted, error) {
	b.mu.RLock()
	c := b.client
	b.mu.RUnlock()
	if c == nil {
		return turntf.RelayAccepted{}, fmt.Errorf("signaling client is nil")
	}
	return c.SendPacket(ctx, input)
}

// SendJSON marshals v as JSON and sends it as a reliable-routed transient packet.
func (b *SignalingBus) SendJSON(ctx context.Context, target turntf.UserRef, v any) (turntf.RelayAccepted, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return turntf.RelayAccepted{}, fmt.Errorf("marshal signaling JSON: %w", err)
	}
	return b.SendPacket(ctx, turntf.SendPacketInput{
		Target:       target,
		Body:         body,
		DeliveryMode: turntf.DeliveryModeRouteRetry,
	})
}

func (b *SignalingBus) supervisorLoop() {
	defer close(b.superDone)
	defer b.signalFirstConnect(errors.New("signaling bus closed"))

	watchDone := make(chan struct{})
	if b.watchNet {
		go func() {
			defer close(watchDone)
			watchNetwork(b.runCtx, b.NotifyNetworkChange)
		}()
	} else {
		close(watchDone)
	}
	defer func() {
		<-watchDone
	}()

	idx := 0
	passFailures := 0
	nonRetryableInPass := 0
	delay := b.initBackoff
	if delay <= 0 {
		delay = defaultInitialBackoff
	}
	maxDelay := b.maxBackoff
	if maxDelay <= 0 {
		maxDelay = defaultMaxBackoff
	}

	for {
		if b.runCtx.Err() != nil {
			return
		}

		urls := b.BaseURLs()
		if len(urls) == 0 {
			return
		}
		if idx >= len(urls) {
			idx = 0
		}
		targetURL := urls[idx]

		attempt, connected, err := b.connectCandidate(targetURL)
		if b.runCtx.Err() != nil {
			if attempt != nil {
				attempt.closeClient()
			}
			return
		}

		if connected {
			b.signalFirstConnect(nil)
			passFailures = 0
			nonRetryableInPass = 0
			delay = b.initBackoff
			if delay <= 0 {
				delay = defaultInitialBackoff
			}
			connectedAt := time.Now()

		connectedWait:
			for {
				select {
				case <-b.runCtx.Done():
					attempt.closeClient()
					b.clearClient(attempt.client)
					return
				case <-attempt.disconnectedCh:
					attempt.closeClient()
					b.clearClient(attempt.client)
					if len(urls) > 1 {
						idx = (idx + 1) % len(urls)
						if b.logger != nil {
							b.logger.Printf("turntf disconnected from %s, failing over to %s", targetURL, urls[idx])
						}
					} else if b.logger != nil {
						b.logger.Printf("turntf disconnected from %s, reconnecting", targetURL)
					}
					break connectedWait
				case <-b.netChangeCh:
					if !b.Connected() {
						if b.logger != nil {
							b.logger.Printf("local network changed while turntf disconnected; reconnecting immediately")
						}
						attempt.closeClient()
						b.clearClient(attempt.client)
						break connectedWait
					}
					if time.Since(connectedAt) < 300*time.Millisecond {
						continue
					}
					if !b.checkClientAlive(attempt.client) {
						if b.logger != nil {
							b.logger.Printf("local network changed and turntf ping failed; reconnecting immediately")
						}
						attempt.closeClient()
						b.clearClient(attempt.client)
						break connectedWait
					}
				}
			}
			continue
		}

		if err != nil {
			if b.LastError() == "" {
				b.handleError(b.runCtx, err)
			}
			if isNonRetryableAuthError(err) {
				nonRetryableInPass++
			}
		}

		passFailures++
		if passFailures >= len(urls) {
			if nonRetryableInPass >= len(urls) {
				b.signalFirstConnect(err)
				return
			}
			if b.logger != nil {
				b.logger.Printf("turntf cluster endpoints unreachable (%d tried), retrying in %s", len(urls), delay)
			}
			timer := time.NewTimer(delay)
			select {
			case <-b.runCtx.Done():
				timer.Stop()
				return
			case <-b.netChangeCh:
				timer.Stop()
				if b.logger != nil {
					b.logger.Printf("local network changed; waking turntf reconnect immediately")
				}
				passFailures = 0
				nonRetryableInPass = 0
				delay = b.initBackoff
				if delay <= 0 {
					delay = defaultInitialBackoff
				}
			case <-timer.C:
				passFailures = 0
				nonRetryableInPass = 0
				delay *= 2
				if delay > maxDelay {
					delay = maxDelay
				}
			}
		}

		idx = (idx + 1) % len(urls)
	}
}

func (b *SignalingBus) checkClientAlive(client PacketClient) bool {
	if client == nil {
		return false
	}
	pinger, ok := client.(interface{ Ping(context.Context) error })
	if !ok {
		return true
	}
	ctx := b.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	pingCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return pinger.Ping(pingCtx) == nil
}

func (b *SignalingBus) connectCandidate(targetURL string) (*busAttempt, bool, error) {
	attempt := &busAttempt{
		bus:            b,
		url:            targetURL,
		errCh:          make(chan error, 1),
		disconnectedCh: make(chan struct{}),
	}

	client, err := b.factory(targetURL, attempt)
	if err != nil {
		return nil, false, err
	}
	attempt.client = client

	attemptCtx, attemptCancel := context.WithTimeout(b.runCtx, b.attemptTTL)
	defer attemptCancel()

	connectErrCh := make(chan error, 1)
	go func() {
		connectErrCh <- client.Connect(attemptCtx)
	}()

	select {
	case <-b.runCtx.Done():
		attemptCancel()
		attempt.closeClient()
		<-connectErrCh
		return attempt, false, b.runCtx.Err()

	case err := <-connectErrCh:
		if err == nil {
			// Ensure active client/URL is recorded even if a mock client didn't invoke OnLogin synchronously.
			if !attempt.loggedIn.Load() {
				b.activateAttempt(client, targetURL)
			}
			return attempt, true, nil
		}
		attempt.closeClient()
		return attempt, false, err

	case err := <-attempt.errCh:
		// If login succeeded concurrently before processing errCh, keep the connected client.
		if attempt.loggedIn.Load() {
			if connErr := <-connectErrCh; connErr == nil {
				return attempt, true, nil
			}
		}
		attemptCancel()
		attempt.closeClient()
		<-connectErrCh
		return attempt, false, err
	}
}

func (b *SignalingBus) signalFirstConnect(err error) {
	b.firstOnce.Do(func() {
		if b.firstCh != nil {
			b.firstCh <- err
		}
	})
}

func (b *SignalingBus) activateAttempt(client PacketClient, targetURL string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busClosed.Load() {
		return
	}
	b.client = client
	b.activeURL = targetURL
}

func (b *SignalingBus) clearClient(client PacketClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == client {
		b.client = nil
	}
}

func (b *SignalingBus) isActiveClient(client PacketClient) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.client == client
}

func (b *SignalingBus) handleLogin(ctx context.Context, info turntf.LoginInfo) {
	b.connected.Store(true)
	b.loginCount.Add(1)
	b.setLastError("")

	b.mu.RLock()
	observers := append([]LoginObserver(nil), b.onLogin...)
	b.mu.RUnlock()
	for _, obs := range observers {
		obs(ctx, info)
	}
}

func (b *SignalingBus) handlePacket(ctx context.Context, pkt turntf.Packet) {
	b.mu.RLock()
	prefixes := append([]prefixEntry(nil), b.prefixRoute...)
	b.mu.RUnlock()

	for _, entry := range prefixes {
		if len(pkt.Body) >= len(entry.prefix) && bytes.Equal(pkt.Body[:len(entry.prefix)], entry.prefix) {
			entry.handler(ctx, pkt)
			return
		}
	}

	var env struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(pkt.Body, &env); err != nil || env.Type == "" {
		return
	}

	b.mu.RLock()
	handlers := append([]JSONHandler(nil), b.jsonRoutes[env.Type]...)
	b.mu.RUnlock()
	for _, h := range handlers {
		h(ctx, pkt, pkt.Body)
	}
}

func (b *SignalingBus) handleError(_ context.Context, err error) {
	if err != nil {
		b.setLastError(err.Error())
		if b.logger != nil {
			b.logger.Printf("turntf error: %v", err)
		}
	}
}

func (b *SignalingBus) handleDisconnect(ctx context.Context, err error) {
	b.connected.Store(false)
	if err != nil {
		b.setLastError(err.Error())
	}
	b.mu.RLock()
	observers := append([]DisconnectObserver(nil), b.onDisconn...)
	b.mu.RUnlock()
	for _, obs := range observers {
		obs(ctx, err)
	}
}

func (b *SignalingBus) setLastError(msg string) {
	b.lastErrMu.Lock()
	b.lastErrText = msg
	b.lastErrMu.Unlock()
}

type busAttempt struct {
	bus            *SignalingBus
	url            string
	client         PacketClient
	loggedIn       atomic.Bool
	closed         atomic.Bool
	errCh          chan error
	disconnectedCh chan struct{}
	disconnOnce    sync.Once
}

func (a *busAttempt) closeClient() {
	a.closed.Store(true)
	if a.client != nil {
		_ = a.client.Close()
	}
}

func (a *busAttempt) OnLogin(ctx context.Context, info turntf.LoginInfo) {
	if a.closed.Load() || a.bus.busClosed.Load() {
		return
	}
	a.loggedIn.Store(true)
	a.bus.activateAttempt(a.client, a.url)
	a.bus.handleLogin(ctx, info)
}

func (a *busAttempt) OnMessage(context.Context, turntf.Message) {}

func (a *busAttempt) OnPacket(ctx context.Context, pkt turntf.Packet) {
	if a.closed.Load() || !a.bus.isActiveClient(a.client) {
		return
	}
	a.bus.handlePacket(ctx, pkt)
}

func (a *busAttempt) OnError(ctx context.Context, err error) {
	if a.closed.Load() {
		return
	}
	a.bus.handleError(ctx, err)
	if !a.loggedIn.Load() {
		select {
		case a.errCh <- err:
		default:
		}
	}
}

func (a *busAttempt) OnDisconnect(ctx context.Context, err error) {
	if a.closed.Load() {
		return
	}
	if a.bus.isActiveClient(a.client) {
		a.bus.handleDisconnect(ctx, err)
		a.disconnOnce.Do(func() {
			close(a.disconnectedCh)
		})
	}
}

type busHandler struct {
	bus *SignalingBus
}

func (h *busHandler) OnLogin(ctx context.Context, info turntf.LoginInfo) {
	h.bus.handleLogin(ctx, info)
}

func (h *busHandler) OnMessage(context.Context, turntf.Message) {}

func (h *busHandler) OnPacket(ctx context.Context, pkt turntf.Packet) {
	h.bus.handlePacket(ctx, pkt)
}

func (h *busHandler) OnError(ctx context.Context, err error) {
	h.bus.handleError(ctx, err)
}

func (h *busHandler) OnDisconnect(ctx context.Context, err error) {
	h.bus.handleDisconnect(ctx, err)
}

func normalizeURLs(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimRight(strings.TrimSpace(entry), "/")
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func isNonRetryableAuthError(err error) bool {
	var srvErr *turntf.ServerError
	if errors.As(err, &srvErr) {
		return srvErr.Code == "unauthorized" || srvErr.Code == "unsupported_protocol_version"
	}
	return false
}
