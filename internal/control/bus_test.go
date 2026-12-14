package control

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	turntf "github.com/tursom/turntf-go"
)

type fakePacketClient struct {
	login     turntf.LoginInfo
	loggedIn  bool
	sent      []turntf.SendPacketInput
	onSend    func(turntf.SendPacketInput)
	connectFn func(context.Context) error
	closeFn   func() error
	pingFn    func(context.Context) error
	closed    atomic.Bool
}

func (f *fakePacketClient) Connect(ctx context.Context) error {
	if f.connectFn != nil {
		return f.connectFn(ctx)
	}
	return nil
}

func (f *fakePacketClient) Close() error {
	f.closed.Store(true)
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

func (f *fakePacketClient) CurrentLogin() (turntf.LoginInfo, bool) {
	return f.login, f.loggedIn
}

func (f *fakePacketClient) SendPacket(_ context.Context, input turntf.SendPacketInput) (turntf.RelayAccepted, error) {
	f.sent = append(f.sent, input)
	if f.onSend != nil {
		f.onSend(input)
	}
	return turntf.RelayAccepted{}, nil
}

func (f *fakePacketClient) Ping(ctx context.Context) error {
	if f.pingFn != nil {
		return f.pingFn(ctx)
	}
	return nil
}

func TestSignalingBusMultiplexing(t *testing.T) {
	fc := &fakePacketClient{
		loggedIn: true,
		login: turntf.LoginInfo{
			SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
		},
	}
	bus := NewSignalingBusWithClient(fc, nil)

	var gotAudio atomic.Int32
	var gotFuture atomic.Int32
	var gotBinary atomic.Int32
	var gotLogin atomic.Int32

	bus.OnLogin(func(context.Context, turntf.LoginInfo) {
		gotLogin.Add(1)
	})
	bus.RegisterJSON("audio_lan_info", func(_ context.Context, _ turntf.Packet, _ []byte) {
		gotAudio.Add(1)
	})
	bus.RegisterJSON("clipboard_sync", func(_ context.Context, _ turntf.Packet, _ []byte) {
		gotFuture.Add(1)
	})
	bus.RegisterPrefix(PacketMagic, func(context.Context, turntf.Packet) {
		gotBinary.Add(1)
	})

	h := bus.Handler()
	h.OnLogin(context.Background(), fc.login)
	if !bus.Connected() || gotLogin.Load() != 1 {
		t.Fatalf("expected connected and login observer called")
	}

	h.OnPacket(context.Background(), turntf.Packet{Body: []byte(`{"type":"audio_lan_info"}`)})
	h.OnPacket(context.Background(), turntf.Packet{Body: []byte(`{"type":"clipboard_sync"}`)})
	h.OnPacket(context.Background(), turntf.Packet{Body: append(append([]byte{}, PacketMagic...), 0x01, 0x02)})
	h.OnPacket(context.Background(), turntf.Packet{Body: []byte(`not-json`)})

	if gotAudio.Load() != 1 || gotFuture.Load() != 1 || gotBinary.Load() != 1 {
		t.Fatalf("unexpected counts: audio=%d future=%d binary=%d", gotAudio.Load(), gotFuture.Load(), gotBinary.Load())
	}

	h.OnDisconnect(context.Background(), nil)
	if bus.Connected() {
		t.Fatalf("expected disconnected state after OnDisconnect")
	}
}

func TestSignalingBusClusterInitialFailover(t *testing.T) {
	urls := []string{
		"https://node1.example.com",
		"https://node2.example.com",
		"https://node3.example.com",
	}

	var mu sync.Mutex
	tried := []string{}
	clients := make(map[string]*fakePacketClient)

	factory := func(baseURL string, handler turntf.Handler) (PacketClient, error) {
		mu.Lock()
		tried = append(tried, baseURL)
		mu.Unlock()

		var fc *fakePacketClient
		fc = &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				if baseURL == "https://node1.example.com" {
					handler.OnError(ctx, errors.New("connection refused"))
					<-ctx.Done()
					return ctx.Err()
				}
				fc.loggedIn = true
				fc.login = turntf.LoginInfo{
					SessionRef: turntf.SessionRef{ServingNodeID: 2, SessionID: "s2"},
				}
				handler.OnLogin(ctx, fc.login)
				return nil
			},
		}
		mu.Lock()
		clients[baseURL] = fc
		mu.Unlock()
		return fc, nil
	}

	bus, err := NewSignalingBusWithFactory(urls, factory, 200*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewSignalingBusWithFactory() error: %v", err)
	}
	defer bus.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := bus.Connect(ctx); err != nil {
		t.Fatalf("Connect() unexpected error: %v", err)
	}

	if got := bus.ActiveBaseURL(); got != "https://node2.example.com" {
		t.Fatalf("ActiveBaseURL() = %q, want node2", got)
	}
	if !bus.Connected() || bus.LoginCount() != 1 {
		t.Fatalf("expected connected=true loginCount=1, got connected=%v loginCount=%d", bus.Connected(), bus.LoginCount())
	}

	mu.Lock()
	node1 := clients["https://node1.example.com"]
	triedCopy := append([]string(nil), tried...)
	mu.Unlock()

	if node1 == nil || !node1.closed.Load() {
		t.Fatalf("expected failed node1 client to be closed")
	}
	if len(triedCopy) != 2 || triedCopy[0] != "https://node1.example.com" || triedCopy[1] != "https://node2.example.com" {
		t.Fatalf("unexpected dial sequence: %v", triedCopy)
	}
}

func TestSignalingBusClusterRuntimeFailoverAndTimeout(t *testing.T) {
	urls := []string{
		"https://node1.example.com",
		"https://node2.example.com",
	}

	var mu sync.Mutex
	var node1Handler turntf.Handler
	var node1Client *fakePacketClient
	reconnectedCh := make(chan struct{})

	factory := func(baseURL string, handler turntf.Handler) (PacketClient, error) {
		var fc *fakePacketClient
		fc = &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				if baseURL == "https://node1.example.com" {
					mu.Lock()
					n1Count := node1Handler != nil
					if !n1Count {
						node1Handler = handler
						node1Client = fc
					}
					mu.Unlock()
					if n1Count {
						// Second attempt on node1 hangs until attempt timeout.
						<-ctx.Done()
						return ctx.Err()
					}
					fc.loggedIn = true
					fc.login = turntf.LoginInfo{
						SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
					}
					handler.OnLogin(ctx, fc.login)
					return nil
				}
				fc.loggedIn = true
				fc.login = turntf.LoginInfo{
					SessionRef: turntf.SessionRef{ServingNodeID: 2, SessionID: "s2"},
				}
				handler.OnLogin(ctx, fc.login)
				close(reconnectedCh)
				return nil
			},
		}
		return fc, nil
	}

	bus, err := NewSignalingBusWithFactory(urls, factory, 60*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewSignalingBusWithFactory() error: %v", err)
	}
	defer bus.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := bus.Connect(ctx); err != nil {
		t.Fatalf("Connect() unexpected error: %v", err)
	}
	if got := bus.ActiveBaseURL(); got != "https://node1.example.com" {
		t.Fatalf("initial ActiveBaseURL() = %q, want node1", got)
	}

	mu.Lock()
	h1 := node1Handler
	c1 := node1Client
	mu.Unlock()

	h1.OnDisconnect(context.Background(), errors.New("eof"))

	select {
	case <-reconnectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for failover to node2")
	}

	if !c1.closed.Load() {
		t.Fatalf("expected disconnected node1 client to be closed")
	}
	if got := bus.ActiveBaseURL(); got != "https://node2.example.com" {
		t.Fatalf("failover ActiveBaseURL() = %q, want node2", got)
	}
	if !bus.Connected() || bus.LoginCount() != 2 {
		t.Fatalf("expected connected=true loginCount=2, got connected=%v loginCount=%d", bus.Connected(), bus.LoginCount())
	}
}

func TestSignalingBusClusterTimeoutMovesToNextNode(t *testing.T) {
	urls := []string{
		"https://hung-node1.example.com",
		"https://healthy-node2.example.com",
	}

	factory := func(baseURL string, handler turntf.Handler) (PacketClient, error) {
		var fc *fakePacketClient
		fc = &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				if baseURL == "https://hung-node1.example.com" {
					<-ctx.Done()
					return ctx.Err()
				}
				fc.loggedIn = true
				fc.login = turntf.LoginInfo{
					SessionRef: turntf.SessionRef{ServingNodeID: 2, SessionID: "s2"},
				}
				handler.OnLogin(ctx, fc.login)
				return nil
			},
		}
		return fc, nil
	}

	bus, err := NewSignalingBusWithFactory(urls, factory, 40*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewSignalingBusWithFactory() error: %v", err)
	}
	defer bus.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := bus.Connect(ctx); err != nil {
		t.Fatalf("Connect() unexpected error: %v", err)
	}
	if got := bus.ActiveBaseURL(); got != "https://healthy-node2.example.com" {
		t.Fatalf("ActiveBaseURL() = %q, want healthy-node2", got)
	}
}

func TestSignalingBusNotifyNetworkChangeWakesBackoff(t *testing.T) {
	var attempts atomic.Int32
	reconnected := make(chan struct{})
	var allowConnect atomic.Bool

	factory := func(_ string, handler turntf.Handler) (PacketClient, error) {
		n := attempts.Add(1)
		var fc *fakePacketClient
		fc = &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				if !allowConnect.Load() {
					return errors.New("network down")
				}
				fc.loggedIn = true
				fc.login = turntf.LoginInfo{
					SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s-recovered"},
				}
				handler.OnLogin(ctx, fc.login)
				if n >= 2 {
					select {
					case <-reconnected:
					default:
						close(reconnected)
					}
				}
				return nil
			},
		}
		return fc, nil
	}

	bus, err := NewSignalingBusWithFactory([]string{"https://node1.example.com"}, factory, 100*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewSignalingBusWithFactory() error: %v", err)
	}
	bus.initBackoff = 5 * time.Second
	bus.maxBackoff = 10 * time.Second
	defer bus.Close()

	// Start Connect asynchronously; first attempt fails and enters 5s backoff.
	connectDone := make(chan error, 1)
	go func() {
		connectDone <- bus.Connect(context.Background())
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && attempts.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	// Simulate Wi-Fi coming back online while bus is sleeping in 5s backoff.
	allowConnect.Store(true)
	startWake := time.Now()
	bus.NotifyNetworkChange()

	select {
	case <-reconnected:
	case <-time.After(800 * time.Millisecond):
		t.Fatalf("timed out waiting for NotifyNetworkChange to wake 5s backoff")
	}
	if elapsed := time.Since(startWake); elapsed > 800*time.Millisecond {
		t.Fatalf("expected wakeup << 5s backoff, took %v", elapsed)
	}
	if err := <-connectDone; err != nil {
		t.Fatalf("Connect() returned error: %v", err)
	}
}

func TestSignalingBusNotifyNetworkChangeDetectsDeadConnectionViaPing(t *testing.T) {
	var attempts atomic.Int32
	reconnected := make(chan struct{})
	var firstClient *fakePacketClient
	var pingDead atomic.Bool

	factory := func(_ string, handler turntf.Handler) (PacketClient, error) {
		n := attempts.Add(1)
		var fc *fakePacketClient
		fc = &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				fc.loggedIn = true
				fc.login = turntf.LoginInfo{
					SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
				}
				handler.OnLogin(ctx, fc.login)
				if n == 2 {
					close(reconnected)
				}
				return nil
			},
			pingFn: func(context.Context) error {
				if n == 1 && pingDead.Load() {
					return errors.New("half-open socket timeout")
				}
				return nil
			},
		}
		if n == 1 {
			firstClient = fc
		}
		return fc, nil
	}

	bus, err := NewSignalingBusWithFactory([]string{"https://node1.example.com"}, factory, 100*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("NewSignalingBusWithFactory() error: %v", err)
	}
	defer bus.Close()

	if err := bus.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error: %v", err)
	}
	// Wait past the 300ms post-connect grace window.
	time.Sleep(350 * time.Millisecond)

	pingDead.Store(true)
	bus.NotifyNetworkChange()

	select {
	case <-reconnected:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for dead connection replacement after NotifyNetworkChange")
	}
	if firstClient == nil || !firstClient.closed.Load() {
		t.Fatalf("expected stale first client to be closed")
	}
	if bus.LoginCount() != 2 {
		t.Fatalf("expected LoginCount=2, got %d", bus.LoginCount())
	}
}
