package app

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tursom/turntf-speaker/internal/config"
)

type fakeModule struct {
	id      string
	mu      sync.Mutex
	started bool
	stopped bool
	state   ModuleState
	events  *[]string
}

func (f *fakeModule) ID() string           { return f.id }
func (f *fakeModule) DisplayName() string  { return f.id }
func (f *fakeModule) Description() string  { return "test module" }
func (f *fakeModule) DefaultEnabled() bool { return true }

func (f *fakeModule) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
	f.state = StateRunning
	*f.events = append(*f.events, "start:"+f.id)
	return nil
}

func (f *fakeModule) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	f.state = StateStopped
	*f.events = append(*f.events, "stop:"+f.id)
	return nil
}

func (f *fakeModule) Snapshot() ModuleSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ModuleSnapshot{
		ID:          f.id,
		DisplayName: f.id,
		State:       f.state,
		UpdatedAt:   time.Now(),
	}
}

func (f *fakeModule) HandleAction(_ context.Context, action string, _ map[string]any) (any, error) {
	return map[string]string{"echo": action}, nil
}

func TestDaemonIPCAndReverseOrderStop(t *testing.T) {
	// macOS Unix socket paths are limited to 104 bytes; use a short /tmp dir.
	tmp, err := os.MkdirTemp("/tmp", "ts-ipc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	cfg := config.Config{
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{"https://turntf.example.com", "https://turntf-2.example.com"},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 4096, UserID: 1036},
			RemoteRule: "audio",
		},
		Daemon: config.DaemonConfig{
			StateDir:   tmp,
			SocketPath: filepath.Join(tmp, "test.sock"),
			PIDFile:    filepath.Join(tmp, "test.pid"),
			LogFile:    filepath.Join(tmp, "test.log"),
		},
	}
	cfg.ApplyDefaults()

	var events []string
	d := NewDaemon(cfg, "pc.yaml", nil, NewLogRing(50, nil))
	m1 := &fakeModule{id: "first", state: StateStopped, events: &events}
	m2 := &fakeModule{id: "second", state: StateStopped, events: &events}
	if err := d.Register(m1); err != nil {
		t.Fatal(err)
	}
	if err := d.Register(m2); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.Run(ctx)
	}()

	var snap DaemonSnapshot
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap, err = QueryStatus(context.Background(), cfg.Daemon.SocketPath, true)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("QueryStatus failed: %v", err)
	}
	if !snap.Running || len(snap.Modules) != 2 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.Turntf.BaseURL != "https://turntf.example.com" || len(snap.Turntf.BaseURLs) != 2 {
		t.Fatalf("unexpected turntf snapshot: %+v", snap.Turntf)
	}

	res, err := SendModuleAction(context.Background(), cfg.Daemon.SocketPath, "first", "ping", nil)
	if err != nil || !res.OK {
		t.Fatalf("SendModuleAction failed: res=%+v err=%v", res, err)
	}

	if err := RequestRemoteShutdown(context.Background(), cfg.Daemon.SocketPath); err != nil {
		t.Fatalf("RequestRemoteShutdown failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("daemon Run returned error: %v", err)
	}

	// Verify reverse shutdown order.
	want := []string{"start:first", "start:second", "stop:second", "stop:first"}
	if len(events) != len(want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events[%d]=%q want=%q (all=%v)", i, events[i], want[i], events)
		}
	}
}
