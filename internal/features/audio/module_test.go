package audio

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
)

type fakeSwitcher struct {
	mu      sync.Mutex
	current string
	outputs []string
	failOn  map[string]error
	history []string
}

func (f *fakeSwitcher) CurrentOutput(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}

func (f *fakeSwitcher) ListOutputs(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.outputs...), nil
}

func (f *fakeSwitcher) SetOutput(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, name)
	if err := f.failOn[name]; err != nil {
		return err
	}
	f.current = name
	return nil
}

type fakeCapture struct {
	mu      sync.Mutex
	started bool
	stopped bool
	done    chan error
}

func (f *fakeCapture) Start(context.Context, CaptureSpec) (<-chan error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
	f.done = make(chan error, 1)
	return f.done, nil
}

func (f *fakeCapture) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	if f.done != nil {
		select {
		case <-f.done:
		default:
			close(f.done)
		}
	}
	return nil
}

type fakeRelay struct {
	mu       sync.Mutex
	pkts     [][]byte
	refreshes atomic.Int32
}

func (f *fakeRelay) Start(context.Context) error { return nil }
func (f *fakeRelay) Close()                      {}
func (f *fakeRelay) LocalAddr() string           { return "127.0.0.1:15002" }
func (f *fakeRelay) Refresh()                    { f.refreshes.Add(1) }
func (f *fakeRelay) Stats() (string, uint64, uint64, uint64, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "open", uint64(len(f.pkts)), 0, 0, 1
}
func (f *fakeRelay) Send(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pkts = append(f.pkts, append([]byte(nil), p...))
	return nil
}

type mockPacketClient struct {
	onSend func(turntf.SendPacketInput)
}

func (mockPacketClient) Connect(context.Context) error          { return nil }
func (mockPacketClient) Close() error                           { return nil }
func (mockPacketClient) CurrentLogin() (turntf.LoginInfo, bool) { return turntf.LoginInfo{}, false }
func (m mockPacketClient) SendPacket(_ context.Context, input turntf.SendPacketInput) (turntf.RelayAccepted, error) {
	if m.onSend != nil {
		m.onSend(input)
	}
	return turntf.RelayAccepted{}, nil
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return port
}

func TestDeviceRestoreAndFallbackOnDisconnect(t *testing.T) {
	sw := &fakeSwitcher{
		current: "AirPods Pro",
		outputs: []string{"BlackHole 2ch", "MacBook Pro Speakers"},
		failOn: map[string]error{
			"AirPods Pro": errors.New("bluetooth device disconnected"),
		},
	}
	dm := NewDeviceManager(sw, "BlackHole 2ch", t.TempDir(), nil)
	prev, err := dm.SwitchToVirtual(context.Background())
	if err != nil || prev != "AirPods Pro" {
		t.Fatalf("SwitchToVirtual failed: prev=%q err=%v", prev, err)
	}
	if cur, _ := sw.CurrentOutput(context.Background()); cur != "BlackHole 2ch" {
		t.Fatalf("expected BlackHole 2ch, got %q", cur)
	}

	if err := dm.Restore(context.Background()); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if cur, _ := sw.CurrentOutput(context.Background()); cur != "MacBook Pro Speakers" {
		t.Fatalf("expected fallback to MacBook Pro Speakers, got %q", cur)
	}
}

func TestModuleRestoresAudioWhenFFmpegExitsUnexpectedly(t *testing.T) {
	rtpPort := freeUDPPort(t)
	rtcpPort := freeUDPPort(t)

	cfg := config.Config{
		Audio: config.AudioConfig{
			Device:        "BlackHole 2ch",
			Bitrate:       "96k",
			LocalRTPPort:  rtpPort,
			LocalRTCPPort: rtcpPort,
			RelayUDPPort:  15002,
		},
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{"https://turntf.example.com"},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 4096, UserID: 1036},
			RemoteRule: "audio",
		},
		Daemon: config.DaemonConfig{StateDir: t.TempDir()},
	}
	cfg.ApplyDefaults()

	sw := &fakeSwitcher{
		current: "MacBook Air Speakers",
		outputs: []string{"BlackHole 2ch", "MacBook Air Speakers"},
		failOn:  map[string]error{},
	}
	capPipe := &fakeCapture{}
	relay := &fakeRelay{}
	bus := control.NewSignalingBusWithClient(mockPacketClient{}, nil)

	fatalCh := make(chan error, 1)
	mod := NewModule(cfg, bus, nil, Dependencies{
		DeviceSwitcher: sw,
		Capture:        capPipe,
		Relay:          relay,
		OnFatal: func(err error) {
			fatalCh <- err
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("mod.Start failed: %v", err)
	}
	if cur, _ := sw.CurrentOutput(context.Background()); cur != "BlackHole 2ch" {
		t.Fatalf("expected BlackHole 2ch active, got %q", cur)
	}

	// Simulate unexpected ffmpeg exit.
	capPipe.done <- errors.New("exit status 1")

	select {
	case err := <-fatalCh:
		if err == nil {
			t.Fatalf("expected non-nil fatal error")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnFatal")
	}

	if cur, _ := sw.CurrentOutput(context.Background()); cur != "MacBook Air Speakers" {
		t.Fatalf("expected MacBook Air Speakers restored after crash, got %q", cur)
	}
	if err := mod.Stop(context.Background()); err != nil {
		t.Fatalf("mod.Stop error: %v", err)
	}
}

func TestModuleEndToEndRelayToDirectAndBack(t *testing.T) {
	rtpPort := freeUDPPort(t)
	rtcpPort := freeUDPPort(t)

	// Mock phone audio receiver on 127.0.0.1:<phoneAudioPort>.
	phoneAudioConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer phoneAudioConn.Close()
	phoneAudioPort := phoneAudioConn.LocalAddr().(*net.UDPAddr).Port

	// Mock phone probe responder on 127.0.0.1:<phoneProbePort>.
	phoneProbeConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer phoneProbeConn.Close()
	phoneProbePort := phoneProbeConn.LocalAddr().(*net.UDPAddr).Port

	var respondProbe sync.Mutex
	allowPong := true
	go func() {
		buf := make([]byte, 256)
		for {
			n, addr, readErr := phoneProbeConn.ReadFromUDP(buf)
			if readErr != nil {
				return
			}
			respondProbe.Lock()
			ok := allowPong
			respondProbe.Unlock()
			if !ok {
				continue
			}
			if len(buf[:n]) > 8 && string(buf[:7]) == "TA-PING" {
				reply := append([]byte("TA-PONG"), buf[7:n]...)
				_, _ = phoneProbeConn.WriteToUDP(reply, addr)
			}
		}
	}()

	cfg := config.Config{
		Audio: config.AudioConfig{
			Device:        "BlackHole 2ch",
			Bitrate:       "96k",
			LocalRTPPort:  rtpPort,
			LocalRTCPPort: rtcpPort,
			RelayUDPPort:  freeUDPPort(t),
		},
		Probe: config.ProbeConfig{
			Interval:           config.Duration{Duration: 60 * time.Millisecond},
			Timeout:            config.Duration{Duration: 80 * time.Millisecond},
			DirectThresholdRTT: config.Duration{Duration: 80 * time.Millisecond},
			UpSuccessCount:     2,
			DownFailCount:      3,
			DefaultAudioPort:   phoneAudioPort,
			DefaultProbePort:   phoneProbePort,
		},
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{"https://turntf.example.com"},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 4096, UserID: 1036},
			RemoteRule: "audio",
		},
		Daemon: config.DaemonConfig{StateDir: t.TempDir()},
	}
	cfg.ApplyDefaults()

	sw := &fakeSwitcher{current: "Built-in Speakers", outputs: []string{"BlackHole 2ch", "Built-in Speakers"}}
	capPipe := &fakeCapture{}
	relay := &fakeRelay{}
	bus := control.NewSignalingBusWithClient(mockPacketClient{}, nil)

	mod := NewModule(cfg, bus, nil, Dependencies{
		DeviceSwitcher: sw,
		Capture:        capPipe,
		Relay:          relay,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("mod.Start failed: %v", err)
	}
	defer func() { _ = mod.Stop(context.Background()) }()

	ffmpegSender, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: rtpPort})
	if err != nil {
		t.Fatal(err)
	}
	defer ffmpegSender.Close()

	// Step 1: initial RTP frame goes via RELAY.
	_, _ = ffmpegSender.Write([]byte("rtp-frame-relay"))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, pkts, _, _, _ := relay.Stats()
		if pkts >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, pkts, _, _, _ := relay.Stats(); pkts == 0 {
		t.Fatalf("expected initial frame to go through relay")
	}

	// Step 2: deliver audio_lan_info over SignalingBus -> probes succeed -> upgrades to DIRECT.
	lanJSON := []byte(`{"type":"audio_lan_info","request_id":"req-1","lan_ips":["127.0.0.1"]}`)
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: cfg.Peer.ServerUser.ToTurntf(),
		Body:   lanJSON,
	})

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mod.Router().Snapshot().Mode == "DIRECT" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mod.Router().Snapshot().Mode != "DIRECT" {
		t.Fatalf("expected router to upgrade to DIRECT, got %+v", mod.Router().Snapshot())
	}

	// Step 3: RTP frame now arrives directly on phoneAudioConn without restarting ffmpeg.
	_, _ = ffmpegSender.Write([]byte("rtp-frame-direct"))
	_ = phoneAudioConn.SetReadDeadline(time.Now().Add(time.Second))
	recvBuf := make([]byte, 128)
	n, _, err := phoneAudioConn.ReadFromUDP(recvBuf)
	if err != nil || string(recvBuf[:n]) != "rtp-frame-direct" {
		t.Fatalf("expected direct UDP RTP frame, got %q err=%v", string(recvBuf[:n]), err)
	}

	// Step 4: stop TA-PONG responses -> router downgrades back to RELAY after 3 failures.
	respondProbe.Lock()
	allowPong = false
	respondProbe.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mod.Router().Snapshot().Mode == "RELAY" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mod.Router().Snapshot().Mode != "RELAY" {
		t.Fatalf("expected router to downgrade back to RELAY, got %+v", mod.Router().Snapshot())
	}
}

func TestModuleFastChannelSwitchingWithDefaultTwoSecondProbeInterval(t *testing.T) {
	rtpPort := freeUDPPort(t)
	rtcpPort := freeUDPPort(t)

	phoneProbeConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer phoneProbeConn.Close()
	phoneProbePort := phoneProbeConn.LocalAddr().(*net.UDPAddr).Port

	var respondProbe sync.Mutex
	allowPong := true
	go func() {
		buf := make([]byte, 256)
		for {
			n, addr, readErr := phoneProbeConn.ReadFromUDP(buf)
			if readErr != nil {
				return
			}
			respondProbe.Lock()
			ok := allowPong
			respondProbe.Unlock()
			if !ok {
				continue
			}
			if len(buf[:n]) > 8 && string(buf[:7]) == "TA-PING" {
				reply := append([]byte("TA-PONG"), buf[7:n]...)
				_, _ = phoneProbeConn.WriteToUDP(reply, addr)
			}
		}
	}()

	cfg := config.Config{
		Audio: config.AudioConfig{
			Device:        "BlackHole 2ch",
			Bitrate:       "96k",
			LocalRTPPort:  rtpPort,
			LocalRTCPPort: rtcpPort,
			RelayUDPPort:  freeUDPPort(t),
		},
		Probe: config.ProbeConfig{
			Interval:           config.Duration{Duration: 2 * time.Second},
			Timeout:            config.Duration{Duration: 120 * time.Millisecond},
			DirectThresholdRTT: config.Duration{Duration: 80 * time.Millisecond},
			UpSuccessCount:     2,
			DownFailCount:      3,
			DefaultAudioPort:   freeUDPPort(t),
			DefaultProbePort:   phoneProbePort,
		},
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{"https://turntf.example.com"},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 4096, UserID: 1036},
			RemoteRule: "audio",
		},
		Daemon: config.DaemonConfig{StateDir: t.TempDir()},
	}
	cfg.ApplyDefaults()

	var discoverCount atomic.Int32
	client := mockPacketClient{
		onSend: func(in turntf.SendPacketInput) {
			var env struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(in.Body, &env) == nil && env.Type == MsgTypeLanDiscover {
				discoverCount.Add(1)
			}
		},
	}

	sw := &fakeSwitcher{current: "Built-in Speakers", outputs: []string{"BlackHole 2ch", "Built-in Speakers"}}
	capPipe := &fakeCapture{}
	relay := &fakeRelay{}
	bus := control.NewSignalingBusWithClient(client, nil)
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{})

	mod := NewModule(cfg, bus, nil, Dependencies{
		DeviceSwitcher: sw,
		Capture:        capPipe,
		Relay:          relay,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("mod.Start failed: %v", err)
	}
	defer func() { _ = mod.Stop(context.Background()) }()

	// Wait briefly for initial discover to finish, then reset counter.
	time.Sleep(50 * time.Millisecond)
	discoverCount.Store(0)

	// 1. Receiving audio_lan_info should promote RELAY -> DIRECT far faster than the 2s probe interval.
	startUpgrade := time.Now()
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: cfg.Peer.ServerUser.ToTurntf(),
		Body:   []byte(`{"type":"audio_lan_info","request_id":"req-fast","lan_ips":["127.0.0.1"]}`),
	})

	deadline := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(deadline) {
		if mod.Router().Snapshot().Mode == "DIRECT" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mod.Router().Snapshot().Mode != "DIRECT" {
		t.Fatalf("expected fast RELAY -> DIRECT upgrade (<700ms) despite 2s probe.interval, got %+v", mod.Router().Snapshot())
	}
	if elapsed := time.Since(startUpgrade); elapsed > 700*time.Millisecond {
		t.Fatalf("upgrade took too long: %v", elapsed)
	}
	if relay.refreshes.Load() == 0 {
		t.Fatalf("expected audio_lan_info to trigger relay Refresh()")
	}

	// 2. Stopping TA-PONG responses should downgrade DIRECT -> RELAY far faster than 3 * 2s = 6s.
	startDowngrade := time.Now()
	respondProbe.Lock()
	allowPong = false
	respondProbe.Unlock()

	deadline = time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if mod.Router().Snapshot().Mode == "RELAY" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mod.Router().Snapshot().Mode != "RELAY" {
		t.Fatalf("expected fast DIRECT -> RELAY downgrade (<1.5s) despite 2s probe.interval, got %+v", mod.Router().Snapshot())
	}
	if elapsed := time.Since(startDowngrade); elapsed > 1500*time.Millisecond {
		t.Fatalf("downgrade took too long: %v", elapsed)
	}

	// Failing direct probe / downgrade should have triggered an immediate audio_lan_discover.
	deadline = time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && discoverCount.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if discoverCount.Load() == 0 {
		t.Fatalf("expected audio_lan_discover to be triggered upon direct path failure")
	}
}

func TestModuleNetworkChangeTriggersImmediateProbeDiscoverAndRefresh(t *testing.T) {
	rtpPort := freeUDPPort(t)
	rtcpPort := freeUDPPort(t)

	cfg := config.Config{
		Audio: config.AudioConfig{
			Device:        "BlackHole 2ch",
			Bitrate:       "96k",
			LocalRTPPort:  rtpPort,
			LocalRTCPPort: rtcpPort,
			RelayUDPPort:  freeUDPPort(t),
		},
		Probe: config.ProbeConfig{
			Interval:           config.Duration{Duration: 10 * time.Second},
			Timeout:            config.Duration{Duration: 80 * time.Millisecond},
			DirectThresholdRTT: config.Duration{Duration: 80 * time.Millisecond},
			UpSuccessCount:     2,
			DownFailCount:      3,
			DefaultAudioPort:   freeUDPPort(t),
			DefaultProbePort:   freeUDPPort(t),
		},
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{"https://turntf.example.com"},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 4096, UserID: 1036},
			RemoteRule: "audio",
		},
		Daemon: config.DaemonConfig{StateDir: t.TempDir()},
	}
	cfg.ApplyDefaults()

	var discoverCount atomic.Int32
	client := mockPacketClient{
		onSend: func(in turntf.SendPacketInput) {
			var env struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(in.Body, &env) == nil && env.Type == MsgTypeLanDiscover {
				discoverCount.Add(1)
			}
		},
	}

	sw := &fakeSwitcher{current: "Built-in Speakers", outputs: []string{"BlackHole 2ch", "Built-in Speakers"}}
	capPipe := &fakeCapture{}
	relay := &fakeRelay{}
	bus := control.NewSignalingBusWithClient(client, nil)
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{})

	mod := NewModule(cfg, bus, nil, Dependencies{
		DeviceSwitcher: sw,
		Capture:        capPipe,
		Relay:          relay,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("mod.Start failed: %v", err)
	}
	defer func() { _ = mod.Stop(context.Background()) }()

	// Wait briefly for initial Start() discover, then reset counters.
	time.Sleep(50 * time.Millisecond)
	discoverCount.Store(0)
	relay.refreshes.Store(0)

	// Simulate local Wi-Fi reconnect notification.
	bus.NotifyNetworkChange()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && (discoverCount.Load() == 0 || relay.refreshes.Load() == 0) {
		time.Sleep(10 * time.Millisecond)
	}
	if discoverCount.Load() == 0 {
		t.Fatalf("expected immediate audio_lan_discover on NotifyNetworkChange")
	}
	if relay.refreshes.Load() == 0 {
		t.Fatalf("expected immediate relay Refresh() on NotifyNetworkChange")
	}
}
