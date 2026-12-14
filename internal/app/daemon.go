package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
)

// LogRing is a thread-safe bounded log buffer + optional writer output.
type LogRing struct {
	mu      sync.Mutex
	maxSize int
	entries []LogEntry
	out     io.Writer
}

func NewLogRing(maxSize int, out io.Writer) *LogRing {
	if maxSize <= 0 {
		maxSize = 200
	}
	return &LogRing{
		maxSize: maxSize,
		out:     out,
	}
}

func (l *LogRing) Printf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	entry := LogEntry{
		Timestamp: time.Now(),
		Message:   strings.TrimRight(msg, "\r\n"),
	}
	l.mu.Lock()
	if len(l.entries) >= l.maxSize {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = entry
	} else {
		l.entries = append(l.entries, entry)
	}
	out := l.out
	l.mu.Unlock()

	if out != nil {
		_, _ = fmt.Fprintf(out, "%s %s\n", entry.Timestamp.Format("15:04:05.000"), entry.Message)
	}
}

func (l *LogRing) Snapshot() []LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := make([]LogEntry, len(l.entries))
	copy(cp, l.entries)
	return cp
}

type managedModule struct {
	mod     Module
	enabled bool
}

// Daemon coordinates the shared turntf SignalingBus, registered feature modules,
// safe ordered cleanup, and the local Unix domain socket IPC API.
type Daemon struct {
	cfg        config.Config
	configPath string
	bus        *control.SignalingBus
	logger     *LogRing

	mu         sync.Mutex
	order      []string
	modules    map[string]*managedModule
	startedAt  time.Time
	rootCtx    context.Context
	rootCancel context.CancelFunc

	ipcListener net.Listener
	ipcServer   *http.Server
	fatalCh     chan error
}

func NewDaemon(cfg config.Config, configPath string, bus *control.SignalingBus, logger *LogRing) *Daemon {
	if logger == nil {
		logger = NewLogRing(200, os.Stderr)
	}
	return &Daemon{
		cfg:        cfg,
		configPath: configPath,
		bus:        bus,
		logger:     logger,
		modules:    make(map[string]*managedModule),
		fatalCh:    make(chan error, 8),
	}
}

// Register adds a feature module to the daemon before Run is called.
func (d *Daemon) Register(mod Module) error {
	if mod == nil {
		return errors.New("module is nil")
	}
	id := mod.ID()
	if id == "" {
		return errors.New("module ID is required")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.modules[id]; exists {
		return fmt.Errorf("module %q already registered", id)
	}
	d.order = append(d.order, id)
	d.modules[id] = &managedModule{
		mod:     mod,
		enabled: mod.DefaultEnabled(),
	}
	return nil
}

// NotifyFatal allows a running module (e.g. unexpected ffmpeg exit) to trigger daemon shutdown.
func (d *Daemon) NotifyFatal(err error) {
	if err == nil {
		return
	}
	select {
	case d.fatalCh <- err:
	default:
	}
}

// Run starts the IPC server, connects SignalingBus, starts enabled modules, and blocks until
// ctx is canceled, /v1/shutdown is requested, or a fatal module error arrives.
// On any exit path, all started modules are stopped in reverse order before closing SignalingBus.
func (d *Daemon) Run(ctx context.Context) error {
	d.mu.Lock()
	d.startedAt = time.Now()
	d.rootCtx, d.rootCancel = context.WithCancel(ctx)
	d.mu.Unlock()

	defer d.cleanupRuntimeFiles()

	if err := d.prepareRuntimeDir(); err != nil {
		return err
	}
	if err := d.writePIDFile(); err != nil {
		return err
	}
	if err := d.startIPC(); err != nil {
		return err
	}
	defer d.stopIPC()

	if d.bus != nil {
		connectDone := make(chan error, 1)
		go func() {
			connectDone <- d.bus.Connect(d.rootCtx)
		}()
		select {
		case err := <-connectDone:
			if err != nil {
				d.logger.Printf("turntf initial connect warning: %v", err)
			} else {
				d.logger.Printf("turntf connected to %s", d.activeBaseURL())
			}
		case <-time.After(1 * time.Second):
			d.logger.Printf("turntf connect still in progress; starting modules while auto-reconnecting")
		case <-d.rootCtx.Done():
			_ = d.bus.Close()
			return nil
		}
		defer func() {
			_ = d.bus.Close()
		}()
	}

	var started []Module
	defer func() {
		// Always stop modules in reverse startup order so cleanup (e.g. SwitchAudioSource) runs reliably.
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d.mu.Lock()
		order := append([]string(nil), d.order...)
		d.mu.Unlock()
		for i := len(order) - 1; i >= 0; i-- {
			d.mu.Lock()
			entry := d.modules[order[i]]
			d.mu.Unlock()
			if entry == nil {
				continue
			}
			if err := entry.mod.Stop(stopCtx); err != nil {
				d.logger.Printf("stop module %s error: %v", entry.mod.ID(), err)
			}
		}
		_ = started
	}()

	d.mu.Lock()
	order := append([]string(nil), d.order...)
	d.mu.Unlock()
	for _, id := range order {
		d.mu.Lock()
		entry := d.modules[id]
		enabled := entry != nil && entry.enabled
		d.mu.Unlock()
		if !enabled {
			continue
		}
		if err := entry.mod.Start(d.rootCtx); err != nil {
			return fmt.Errorf("start module %s: %w", id, err)
		}
		started = append(started, entry.mod)
	}

	select {
	case <-d.rootCtx.Done():
		return nil
	case err := <-d.fatalCh:
		d.logger.Printf("fatal module error: %v", err)
		d.rootCancel()
		return err
	}
}

func (d *Daemon) RequestShutdown() {
	d.mu.Lock()
	cancel := d.rootCancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) EnableModule(id string) error {
	d.mu.Lock()
	entry, ok := d.modules[id]
	ctx := d.rootCtx
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown module %q", id)
	}
	if ctx == nil {
		return errors.New("daemon is not running")
	}
	if err := entry.mod.Start(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	entry.enabled = true
	d.mu.Unlock()
	d.logger.Printf("module %s enabled", id)
	return nil
}

func (d *Daemon) DisableModule(id string) error {
	d.mu.Lock()
	entry, ok := d.modules[id]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown module %q", id)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := entry.mod.Stop(stopCtx); err != nil {
		return err
	}
	d.mu.Lock()
	entry.enabled = false
	d.mu.Unlock()
	d.logger.Printf("module %s disabled", id)
	return nil
}

func (d *Daemon) HandleModuleAction(ctx context.Context, id, action string, params map[string]any) (any, error) {
	d.mu.Lock()
	entry, ok := d.modules[id]
	d.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown module %q", id)
	}
	return entry.mod.HandleAction(ctx, action, params)
}

func (d *Daemon) Snapshot(includeLogs bool) DaemonSnapshot {
	d.mu.Lock()
	order := append([]string(nil), d.order...)
	entries := make([]*managedModule, 0, len(order))
	for _, id := range order {
		entries = append(entries, d.modules[id])
	}
	startedAt := d.startedAt
	d.mu.Unlock()

	mods := make([]ModuleSnapshot, 0, len(entries))
	for _, entry := range entries {
		snap := entry.mod.Snapshot()
		snap.Enabled = entry.enabled
		mods = append(mods, snap)
	}

	tStatus := TurntfStatus{
		BaseURL:    d.activeBaseURL(),
		BaseURLs:   append([]string(nil), d.cfg.Turntf.BaseURLs...),
		PeerNodeID: d.cfg.Peer.ServerUser.NodeID,
		PeerUserID: d.cfg.Peer.ServerUser.UserID,
		PeerRule:   d.cfg.Peer.RemoteRule,
	}
	if d.bus != nil {
		tStatus.Connected = d.bus.Connected()
		tStatus.LoginCount = d.bus.LoginCount()
		tStatus.LastError = d.bus.LastError()
		if login, ok := d.bus.CurrentLogin(); ok {
			tStatus.SessionID = login.SessionRef.SessionID
			tStatus.ServingNode = login.SessionRef.ServingNodeID
		}
	}

	var uptime int64
	if !startedAt.IsZero() {
		uptime = int64(time.Since(startedAt).Seconds())
	}

	snap := DaemonSnapshot{
		Running:    true,
		PID:        os.Getpid(),
		StartedAt:  startedAt,
		UptimeSec:  uptime,
		ConfigPath: d.configPath,
		SocketPath: d.cfg.Daemon.SocketPath,
		Turntf:     tStatus,
		Modules:    mods,
	}
	if includeLogs && d.logger != nil {
		snap.Logs = d.logger.Snapshot()
	}
	return snap
}

func (d *Daemon) activeBaseURL() string {
	if d.bus != nil {
		if u := d.bus.ActiveBaseURL(); u != "" {
			return u
		}
	}
	if len(d.cfg.Turntf.BaseURLs) > 0 {
		return d.cfg.Turntf.BaseURLs[0]
	}
	return ""
}

func (d *Daemon) prepareRuntimeDir() error {
	dirs := []string{
		d.cfg.Daemon.StateDir,
		filepath.Dir(d.cfg.Daemon.SocketPath),
		filepath.Dir(d.cfg.Daemon.PIDFile),
		filepath.Dir(d.cfg.Daemon.LogFile),
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create runtime dir %s: %w", dir, err)
		}
	}
	return nil
}

func (d *Daemon) writePIDFile() error {
	if d.cfg.Daemon.PIDFile == "" {
		return nil
	}
	if existingPID, alive := ReadAlivePID(d.cfg.Daemon.PIDFile); alive && existingPID != os.Getpid() {
		return fmt.Errorf("turntf-speaker already running with pid %d", existingPID)
	}
	return os.WriteFile(d.cfg.Daemon.PIDFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
}

func (d *Daemon) cleanupRuntimeFiles() {
	if d.cfg.Daemon.SocketPath != "" {
		_ = os.Remove(d.cfg.Daemon.SocketPath)
	}
	if d.cfg.Daemon.PIDFile != "" {
		if data, err := os.ReadFile(d.cfg.Daemon.PIDFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid == os.Getpid() {
				_ = os.Remove(d.cfg.Daemon.PIDFile)
			}
		}
	}
}
