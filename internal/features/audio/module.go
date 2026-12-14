package audio

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/app"
	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
	"github.com/tursom/turntf-speaker/internal/routing"
)

type Logger interface {
	Printf(format string, args ...any)
}

// RelayTransport abstracts control.UDPRelay so Module can be tested cleanly.
type RelayTransport interface {
	Start(ctx context.Context) error
	Close()
	Send(payload []byte) error
	LocalAddr() string
	Stats() (state string, pktsSent, bytesSent, pktsDropped, opens uint64)
}

// ModuleDetails provides structured audio telemetry for CLI and UI clients.
type ModuleDetails struct {
	Backend         string           `json:"backend,omitempty"`
	FrameDurationMs int              `json:"frame_duration_ms,omitempty"`
	BufferFrames    int              `json:"buffer_frames,omitempty"`
	VirtualDevice   string           `json:"virtual_device"`
	PreviousDevice string           `json:"previous_device,omitempty"`
	DeviceActive   bool             `json:"device_active"`
	RestoredTo     string           `json:"restored_to,omitempty"`
	Bitrate        string           `json:"bitrate"`
	LocalRTPPort   int              `json:"local_rtp_port"`
	LocalRTCPPort  int              `json:"local_rtcp_port"`
	RelayListen    string           `json:"relay_listen,omitempty"`
	RelayState     string           `json:"relay_state"`
	RelayPktsSent  uint64           `json:"relay_packets_sent"`
	RelayBytesSent uint64           `json:"relay_bytes_sent"`
	RelayDropped   uint64           `json:"relay_packets_dropped"`
	RelayOpens     uint64           `json:"relay_opens"`
	Router         routing.Snapshot `json:"router"`
}

// Module implements app.Module for macOS system audio capture + adaptive DIRECT/RELAY streaming.
type Module struct {
	cfg      config.Config
	bus      *control.SignalingBus
	relay    RelayTransport
	router   *routing.Router
	devices  *DeviceManager
	capture  CapturePipeline
	logger   Logger
	onFatal  func(error)

	mu             sync.Mutex
	running        bool
	state          app.ModuleState
	lastErr        string
	updatedAt      time.Time
	runCtx         context.Context
	runCancel      context.CancelFunc
	rtpConn        *net.UDPConn
	rtcpConn       *net.UDPConn
	wg                  sync.WaitGroup
	probeWakeCh         chan struct{}
	discoverWakeCh      chan struct{}
	discoverForceWakeCh chan struct{}
	refreshWakeCh       chan struct{}
}

type Dependencies struct {
	DeviceSwitcher DeviceSwitcher
	Capture        CapturePipeline
	Relay          RelayTransport
	Prober         routing.Prober
	DialDirect     routing.DirectDialer
	OnFatal        func(error)
}

func NewModule(cfg config.Config, bus *control.SignalingBus, logger Logger, deps Dependencies) *Module {
	if deps.DeviceSwitcher == nil {
		deps.DeviceSwitcher = SwitchAudioSourceSwitcher{BinaryPath: cfg.Audio.SwitchPath}
	}
	if deps.Capture == nil {
		deps.Capture = NewCapturePipeline(cfg.Audio.Backend, cfg.Audio.FFmpegPath, logger)
	}
	if deps.Relay == nil {
		deps.Relay = control.NewUDPRelay(bus, control.UDPRelayConfig{
			ServerUser:       cfg.Peer.ServerUser.ToTurntf(),
			RemoteRule:       cfg.Peer.RemoteRule,
			LocalListenAddr:  fmt.Sprintf("127.0.0.1:%d", cfg.Audio.RelayUDPPort),
			HandshakeTimeout: cfg.Peer.HandshakeTimeout.Duration,
			UDPIdleTimeout:   cfg.Peer.UDPIdleTimeout.Duration,
		}, logger)
	}

	m := &Module{
		cfg:            cfg,
		bus:            bus,
		relay:          deps.Relay,
		devices:        NewDeviceManager(deps.DeviceSwitcher, cfg.Audio.Device, cfg.Daemon.StateDir, logger),
		capture:        deps.Capture,
		logger:         logger,
		onFatal:        deps.OnFatal,
		state:          app.StateStopped,
		updatedAt:      time.Now(),
		probeWakeCh:         make(chan struct{}, 1),
		discoverWakeCh:      make(chan struct{}, 1),
		discoverForceWakeCh: make(chan struct{}, 1),
		refreshWakeCh:       make(chan struct{}, 1),
	}

	relayLabel := fmt.Sprintf("turntf-relay (127.0.0.1:%d -> %s)", cfg.Audio.RelayUDPPort, cfg.Peer.RemoteRule)
	m.router = routing.NewRouter(routing.RouterConfig{
		DirectThresholdRTT: cfg.Probe.DirectThresholdRTT.Duration,
		UpSuccessCount:     cfg.Probe.UpSuccessCount,
		DownFailCount:      cfg.Probe.DownFailCount,
		DefaultAudioPort:   cfg.Probe.DefaultAudioPort,
		DefaultProbePort:   cfg.Probe.DefaultProbePort,
		FallbackLANIPs:     cfg.Probe.FallbackLANIPs,
		RelayTargetLabel:   relayLabel,
		Prober:             deps.Prober,
		DialDirect:         deps.DialDirect,
		Logger:             logger,
		OnTransition: func(routing.TransitionEvent) {
			m.triggerDiscoverForce()
		},
	}, deps.Relay)

	if bus != nil {
		bus.RegisterJSON(MsgTypeLanInfo, m.handleLanInfo)
		bus.OnLogin(func(_ context.Context, _ turntf.LoginInfo) {
			m.mu.Lock()
			active := m.running
			m.mu.Unlock()
			if active {
				m.triggerDiscoverForce()
				m.triggerProbe()
			}
		})
		bus.OnNetworkChange(func(_ context.Context) {
			m.mu.Lock()
			active := m.running
			m.mu.Unlock()
			if active {
				m.router.RefreshDirect()
				m.triggerProbe()
				m.triggerDiscoverForce()
				m.triggerRelayRefresh()
			}
		})
	}
	return m
}

func (m *Module) ID() string          { return "audio" }
func (m *Module) DisplayName() string { return "System Audio Stream" }
func (m *Module) Description() string {
	return "Captures macOS audio via CoreAudio/libopus (or ffmpeg fallback) and adaptively routes DIRECT LAN or turntf RELAY."
}
func (m *Module) DefaultEnabled() bool { return m.cfg.Audio.IsEnabled() }

func (m *Module) Router() *routing.Router { return m.router }

func (m *Module) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	m.state = app.StateStarting
	m.lastErr = ""
	m.updatedAt = time.Now()
	runCtx, runCancel := context.WithCancel(ctx)
	m.runCtx = runCtx
	m.runCancel = runCancel
	m.mu.Unlock()

	cleanupOnErr := func(err error) error {
		_ = m.Stop(context.Background())
		m.mu.Lock()
		m.state = app.StateError
		m.lastErr = err.Error()
		m.updatedAt = time.Now()
		m.mu.Unlock()
		return err
	}

	if err := m.relay.Start(runCtx); err != nil {
		return cleanupOnErr(fmt.Errorf("start relay: %w", err))
	}

	rtpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: m.cfg.Audio.LocalRTPPort})
	if err != nil {
		return cleanupOnErr(fmt.Errorf("listen local RTP port %d: %w", m.cfg.Audio.LocalRTPPort, err))
	}
	m.mu.Lock()
	m.rtpConn = rtpConn
	m.mu.Unlock()

	if m.cfg.Audio.LocalRTCPPort > 0 {
		rtcpConn, rtcpErr := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: m.cfg.Audio.LocalRTCPPort})
		if rtcpErr != nil {
			if m.logger != nil {
				m.logger.Printf("warning: listen local RTCP port %d failed: %v", m.cfg.Audio.LocalRTCPPort, rtcpErr)
			}
		} else {
			m.mu.Lock()
			m.rtcpConn = rtcpConn
			m.mu.Unlock()
			m.wg.Add(1)
			go m.drainRTCP(rtcpConn)
		}
	}

	if _, err := m.devices.SwitchToVirtual(runCtx); err != nil {
		return cleanupOnErr(fmt.Errorf("switch audio device: %w", err))
	}

	ffmpegDone, err := m.capture.Start(runCtx, CaptureSpec{
		Device:          m.cfg.Audio.Device,
		Bitrate:         m.cfg.Audio.Bitrate,
		FrameDurationMs: m.cfg.Audio.FrameDurationMs,
		BufferFrames:    m.cfg.Audio.BufferFrames,
		LocalRTPPort:    m.cfg.Audio.LocalRTPPort,
		LocalRTCPPort:   m.cfg.Audio.LocalRTCPPort,
		OnPacket:        m.router.ForwardPacket,
	})
	if err != nil {
		return cleanupOnErr(err)
	}

	m.mu.Lock()
	m.running = true
	m.state = app.StateRunning
	m.updatedAt = time.Now()
	m.mu.Unlock()

	drainSignal(m.probeWakeCh)
	drainSignal(m.discoverWakeCh)
	drainSignal(m.discoverForceWakeCh)
	drainSignal(m.refreshWakeCh)

	m.wg.Add(4)
	go m.forwardRTP(rtpConn)
	go m.probeLoop(runCtx)
	go m.discoverLoop(runCtx)
	go m.watchCapture(runCtx, ffmpegDone)

	if m.bus != nil && m.bus.Connected() {
		m.triggerDiscover()
	}
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.mu.Lock()
	if m.runCancel == nil && !m.running && m.rtpConn == nil && m.rtcpConn == nil {
		m.state = app.StateStopped
		m.updatedAt = time.Now()
		m.mu.Unlock()
		return nil
	}
	m.running = false
	m.state = app.StateStopping
	m.updatedAt = time.Now()
	cancel := m.runCancel
	m.runCancel = nil
	rtpConn := m.rtpConn
	m.rtpConn = nil
	rtcpConn := m.rtcpConn
	m.rtcpConn = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	var errs []error
	if err := m.capture.Stop(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := m.devices.Restore(ctx); err != nil {
		errs = append(errs, err)
	}
	if rtpConn != nil {
		_ = rtpConn.Close()
	}
	if rtcpConn != nil {
		_ = rtcpConn.Close()
	}

	m.wg.Wait()
	m.relay.Close()
	m.router.Close()

	m.mu.Lock()
	m.state = app.StateStopped
	m.updatedAt = time.Now()
	m.mu.Unlock()
	return errors.Join(errs...)
}

func (m *Module) forwardRTP(conn *net.UDPConn) {
	defer m.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if err := m.router.ForwardPacket(buf[:n]); err != nil {
			if m.logger != nil {
				// Avoid flooding logs at 50fps; router records transitions itself.
			}
		}
	}
}

func (m *Module) drainRTCP(conn *net.UDPConn) {
	defer m.wg.Done()
	buf := make([]byte, 4096)
	for {
		if _, _, err := conn.ReadFromUDP(buf); err != nil {
			return
		}
	}
}

func (m *Module) probeLoop(ctx context.Context) {
	defer m.wg.Done()

	cfgInterval := m.cfg.Probe.Interval.Duration
	if cfgInterval <= 0 {
		cfgInterval = config.DefaultProbeInterval
	}
	cfgTimeout := m.cfg.Probe.Timeout.Duration
	if cfgTimeout <= 0 {
		cfgTimeout = config.DefaultProbeTimeout
	}

	fastUpgradeDelay := minDuration(cfgInterval, 60*time.Millisecond)
	fastFailDelay := minDuration(cfgInterval, 50*time.Millisecond)
	directHealthDelay := minDuration(cfgInterval, 500*time.Millisecond)
	relayProbeDelay := minDuration(cfgInterval, 1*time.Second)

	// Run an initial probe promptly in case fallback_lan_ips is populated.
	m.router.ProbeOnce(ctx, cfgTimeout)
	lastFullProbe := time.Now()

	timer := time.NewTimer(nextProbeDelay(m.router.ProbeHint(), cfgInterval, fastUpgradeDelay, fastFailDelay, directHealthDelay, relayProbeDelay))
	defer timer.Stop()

	resetTimer := func(d time.Duration) {
		if d < 10*time.Millisecond {
			d = 10 * time.Millisecond
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.probeWakeCh:
			m.router.ProbeOnce(ctx, cfgTimeout)
			lastFullProbe = time.Now()
		case <-timer.C:
			hint := m.router.ProbeHint()
			if hint.Mode == routing.ModeDirect && !hint.ActiveFailing && time.Since(lastFullProbe) < cfgInterval {
				m.router.ProbeActive(ctx, cfgTimeout)
			} else {
				m.router.ProbeOnce(ctx, cfgTimeout)
				lastFullProbe = time.Now()
			}
		}

		hint := m.router.ProbeHint()
		if hint.ActiveFailing {
			m.triggerDiscover()
		}
		resetTimer(nextProbeDelay(hint, cfgInterval, fastUpgradeDelay, fastFailDelay, directHealthDelay, relayProbeDelay))
	}
}

func (m *Module) discoverLoop(ctx context.Context) {
	defer m.wg.Done()

	const (
		relayDiscoverInterval = 2 * time.Second
		minDiscoverGap        = 1 * time.Second
	)

	var lastDiscoverAt time.Time

	discoverInterval := func() time.Duration {
		hint := m.router.ProbeHint()
		if (hint.Mode == routing.ModeRelay && hint.Override != routing.OverrideForceRelay) || hint.ActiveFailing {
			return minDuration(config.DefaultDiscoveryInterval, relayDiscoverInterval)
		}
		return config.DefaultDiscoveryInterval
	}

	timer := time.NewTimer(discoverInterval())
	defer timer.Stop()

	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	runDiscover := func(respectGap bool) {
		if m.bus == nil || !m.bus.Connected() {
			return
		}
		if respectGap && !lastDiscoverAt.IsZero() && time.Since(lastDiscoverAt) < minDiscoverGap {
			return
		}
		if m.sendDiscover(ctx) {
			lastDiscoverAt = time.Now()
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.discoverForceWakeCh:
			runDiscover(false)
		case <-m.discoverWakeCh:
			runDiscover(true)
		case <-m.refreshWakeCh:
			if refresher, ok := m.relay.(interface{ Refresh() }); ok {
				refresher.Refresh()
			}
		case <-timer.C:
			runDiscover(false)
		}
		resetTimer(discoverInterval())
	}
}

func nextProbeDelay(
	hint routing.ProbeHint,
	cfgInterval, fastUpgradeDelay, fastFailDelay, directHealthDelay, relayProbeDelay time.Duration,
) time.Duration {
	if hint.Override == routing.OverrideForceRelay {
		return cfgInterval
	}
	if hint.Mode == routing.ModeDirect {
		if hint.ActiveFailing && hint.Override == routing.OverrideAuto {
			return fastFailDelay
		}
		return directHealthDelay
	}
	if hint.WarmingUp {
		return fastUpgradeDelay
	}
	if hint.HasCandidates {
		return relayProbeDelay
	}
	return cfgInterval
}

func minDuration(a, b time.Duration) time.Duration {
	if a > 0 && a < b {
		return a
	}
	return b
}

func (m *Module) triggerProbe() {
	if m.probeWakeCh == nil {
		return
	}
	select {
	case m.probeWakeCh <- struct{}{}:
	default:
	}
}

func (m *Module) triggerDiscover() {
	if m.discoverWakeCh == nil {
		return
	}
	select {
	case m.discoverWakeCh <- struct{}{}:
	default:
	}
}

func (m *Module) triggerDiscoverForce() {
	if m.discoverForceWakeCh == nil {
		return
	}
	select {
	case m.discoverForceWakeCh <- struct{}{}:
	default:
	}
}

func (m *Module) triggerRelayRefresh() {
	if m.refreshWakeCh == nil {
		return
	}
	select {
	case m.refreshWakeCh <- struct{}{}:
	default:
	}
}

func drainSignal(ch chan struct{}) {
	if ch == nil {
		return
	}
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (m *Module) watchCapture(ctx context.Context, done <-chan error) {
	defer m.wg.Done()
	if done == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case err, ok := <-done:
		if ctx.Err() != nil {
			return
		}
		if !ok || err == nil {
			err = errors.New("audio capture stopped unexpectedly")
		} else {
			err = fmt.Errorf("audio capture exited unexpectedly: %w", err)
		}
		if m.logger != nil {
			m.logger.Printf("%v; restoring audio output device", err)
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.devices.Restore(restoreCtx)
		cancel()

		m.mu.Lock()
		m.lastErr = err.Error()
		m.state = app.StateError
		m.updatedAt = time.Now()
		m.mu.Unlock()

		if m.onFatal != nil {
			m.onFatal(err)
		}
	}
}

func (m *Module) sendDiscover(ctx context.Context) bool {
	if m.bus == nil {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	msg := NewAudioLanDiscover(time.Now())
	msg.SourceIP = m.router.DirectSourceIP()
	if _, err := m.bus.SendJSON(reqCtx, m.cfg.Peer.ServerUser.ToTurntf(), msg); err != nil {
		if m.logger != nil {
			m.logger.Printf("send audio_lan_discover failed: %v", err)
		}
		return false
	}
	return true
}

func (m *Module) handleLanInfo(ctx context.Context, pkt turntf.Packet, raw []byte) {
	if pkt.Sender != m.cfg.Peer.ServerUser.ToTurntf() {
		return
	}
	info, err := ParseAudioLanInfo(raw, m.cfg.Probe.DefaultAudioPort, m.cfg.Probe.DefaultProbePort)
	if err != nil {
		if m.logger != nil {
			m.logger.Printf("ignore invalid audio_lan_info: %v", err)
		}
		return
	}
	if m.logger != nil {
		m.logger.Printf("received audio_lan_info: lan_ips=%v audio_port=%d probe_port=%d", info.LanIPs, info.AudioUDPPort, info.ProbeUDPPort)
	}
	m.router.UpdateCandidates(info.LanIPs, info.AudioUDPPort, info.ProbeUDPPort)

	m.mu.Lock()
	active := m.running
	m.mu.Unlock()
	if active {
		m.triggerProbe()
		m.triggerRelayRefresh()
	}
	_ = ctx
}

func (m *Module) HandleAction(ctx context.Context, action string, params map[string]any) (any, error) {
	switch action {
	case "set_route_mode":
		modeStr, _ := params["mode"].(string)
		if err := m.router.SetOverride(routing.OverrideMode(modeStr)); err != nil {
			return nil, err
		}
		return m.router.Snapshot(), nil
	case "discover_lan":
		m.sendDiscover(ctx)
		m.router.ProbeOnce(ctx, m.cfg.Probe.Timeout.Duration)
		return m.router.Snapshot(), nil
	default:
		return nil, fmt.Errorf("unknown audio action %q", action)
	}
}

func (m *Module) Snapshot() app.ModuleSnapshot {
	m.mu.Lock()
	state := m.state
	lastErr := m.lastErr
	updatedAt := m.updatedAt
	m.mu.Unlock()

	rs := m.router.Snapshot()
	prevDev, devActive, restoredTo := m.devices.Info()
	rState, rPkts, rBytes, rDrop, rOpens := m.relay.Stats()

	summary := string(rs.Mode)
	if rs.Mode == routing.ModeDirect {
		if rs.LastRTTMs != nil {
			summary = fmt.Sprintf("DIRECT • %s (%dms)", rs.Target, *rs.LastRTTMs)
		} else {
			summary = fmt.Sprintf("DIRECT • %s", rs.Target)
		}
	} else {
		summary = fmt.Sprintf("RELAY • %s", rs.Target)
	}

	return app.ModuleSnapshot{
		ID:          m.ID(),
		DisplayName: m.DisplayName(),
		Description: m.Description(),
		State:       state,
		Summary:     summary,
		LastError:   lastErr,
		UpdatedAt:   updatedAt,
		Actions: []app.ActionDescriptor{
			{
				ID:      "set_route_mode",
				Label:   "Route Mode",
				Kind:    "choice",
				Param:   "mode",
				Options: []string{string(routing.OverrideAuto), string(routing.OverrideForceDirect), string(routing.OverrideForceRelay)},
				Current: string(rs.Override),
			},
			{
				ID:    "discover_lan",
				Label: "Refresh LAN & Probe",
				Kind:  "button",
			},
		},
		Details: ModuleDetails{
			Backend:         backendNameOf(m.capture, m.cfg.Audio.Backend),
			FrameDurationMs: m.cfg.Audio.FrameDurationMs,
			BufferFrames:    m.cfg.Audio.BufferFrames,
			VirtualDevice:   m.cfg.Audio.Device,
			PreviousDevice: prevDev,
			DeviceActive:   devActive,
			RestoredTo:     restoredTo,
			Bitrate:        m.cfg.Audio.Bitrate,
			LocalRTPPort:   m.cfg.Audio.LocalRTPPort,
			LocalRTCPPort:  m.cfg.Audio.LocalRTCPPort,
			RelayListen:    m.relay.LocalAddr(),
			RelayState:     rState,
			RelayPktsSent:  rPkts,
			RelayBytesSent: rBytes,
			RelayDropped:   rDrop,
			RelayOpens:     rOpens,
			Router:         rs,
		},
	}
}
