package media

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/app"
	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
)

type Logger interface {
	Printf(format string, args ...any)
}

type MediaKey string

const (
	MediaKeyPlayPause MediaKey = "play_pause"
	MediaKeyNext      MediaKey = "next"
	MediaKeyPrevious  MediaKey = "previous"
)

// MediaControlDriver abstracts media-control CLI streaming and command execution.
type MediaControlDriver interface {
	Available() bool
	Stream(ctx context.Context, onState func(AudioMediaState)) error
	Execute(ctx context.Context, cmd AudioMediaCommand) error
}

// AppleScriptDriver abstracts osascript Now Playing queries and Music/Spotify control.
type AppleScriptDriver interface {
	Query(ctx context.Context) (AudioMediaState, error)
	Execute(ctx context.Context, cmd AudioMediaCommand) (handled bool, err error)
}

// HIDDriver abstracts system media key injection fallback.
type HIDDriver interface {
	SendMediaKey(key MediaKey) error
}

type defaultMediaControlDriver struct {
	backend *MediaControlBackend
}

func (d defaultMediaControlDriver) Available() bool {
	_, err := d.backend.ResolveBinary()
	return err == nil
}

func (d defaultMediaControlDriver) Stream(ctx context.Context, onState func(AudioMediaState)) error {
	return d.backend.Stream(ctx, onState)
}

func (d defaultMediaControlDriver) Execute(ctx context.Context, cmd AudioMediaCommand) error {
	return d.backend.Execute(ctx, cmd)
}

// ModuleDetails exposes media telemetry to CLI and UI clients.
type ModuleDetails struct {
	Backend               string          `json:"backend"`
	ActiveBackend         string          `json:"active_backend"`
	MediaControlAvailable bool            `json:"media_control_available"`
	State                 AudioMediaState `json:"state"`
	StatesSent            uint64          `json:"states_sent"`
	CommandsReceived      uint64          `json:"commands_received"`
	CommandsExecuted      uint64          `json:"commands_executed"`
	CommandsRejected      uint64          `json:"commands_rejected"`
}

type Dependencies struct {
	MediaControl     MediaControlDriver
	AppleScript      AppleScriptDriver
	HID              HIDDriver
	ArtworkProcessor func(rawB64, rawMime string) (ProcessedArtwork, error)
	Now              func() time.Time
}

// Module implements app.Module for macOS Now Playing sync & remote playback control.
type Module struct {
	cfg         config.Config
	bus         *control.SignalingBus
	mc          MediaControlDriver
	appleScript AppleScriptDriver
	hid         HIDDriver
	artworkFn   func(rawB64, rawMime string) (ProcessedArtwork, error)
	nowFn       func() time.Time
	logger      Logger

	mu            sync.Mutex
	running       bool
	state         app.ModuleState
	activeBackend string
	lastErr       string
	updatedAt     time.Time
	runCtx        context.Context
	runCancel     context.CancelFunc
	wg            sync.WaitGroup
	pollNowCh     chan struct{}

	publishMu     sync.Mutex
	current       AudioMediaState
	lastSent      AudioMediaState
	hasSent       bool
	lastSentAt    time.Time
	lastRawArtSum [32]byte
	hasRawArtSum  bool
	cachedArtHash string
	cachedArtMime string
	cachedArtData string

	statesSent   atomic.Uint64
	cmdsReceived atomic.Uint64
	cmdsExecuted atomic.Uint64
	cmdsRejected atomic.Uint64
}

func NewModule(cfg config.Config, bus *control.SignalingBus, logger Logger, deps Dependencies) *Module {
	if deps.MediaControl == nil {
		deps.MediaControl = defaultMediaControlDriver{
			backend: &MediaControlBackend{
				BinaryPath: cfg.Media.MediaControlPath,
				Logger:     logger,
			},
		}
	}
	if deps.AppleScript == nil {
		deps.AppleScript = &AppleScriptBackend{}
	}
	if deps.HID == nil {
		deps.HID = SystemHIDBackend{}
	}
	if deps.ArtworkProcessor == nil {
		deps.ArtworkProcessor = ProcessArtwork
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}

	m := &Module{
		cfg:         cfg,
		bus:         bus,
		mc:          deps.MediaControl,
		appleScript: deps.AppleScript,
		hid:         deps.HID,
		artworkFn:   deps.ArtworkProcessor,
		nowFn:       deps.Now,
		logger:      logger,
		state:       app.StateStopped,
		updatedAt:   deps.Now(),
		pollNowCh:   make(chan struct{}, 1),
		current:     StoppedState(deps.Now()),
	}

	if bus != nil {
		bus.RegisterJSON(MsgTypeMediaCommand, m.handleMediaCommand)
		bus.OnLogin(func(ctx context.Context, _ turntf.LoginInfo) {
			m.mu.Lock()
			active := m.running
			m.mu.Unlock()
			if active {
				go m.publishCurrent(ctx, true)
			}
		})
	}
	return m
}

func (m *Module) ID() string          { return "media" }
func (m *Module) DisplayName() string { return "Media Control" }
func (m *Module) Description() string {
	return "Syncs macOS Now Playing metadata and executes remote playback commands via media-control / AppleScript / HID."
}
func (m *Module) DefaultEnabled() bool { return m.cfg.Media.IsEnabled() }

func (m *Module) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	backendCfg := strings.ToLower(strings.TrimSpace(m.cfg.Media.Backend))
	if backendCfg == "" {
		backendCfg = config.DefaultMediaBackend
	}
	if backendCfg == "media-control" && !m.mc.Available() {
		err := errors.New("media-control not found (install: brew tap ungive/media-control && brew install media-control)")
		m.state = app.StateError
		m.lastErr = err.Error()
		m.updatedAt = m.nowFn()
		m.mu.Unlock()
		return err
	}

	runCtx, runCancel := context.WithCancel(ctx)
	m.running = true
	m.state = app.StateRunning
	m.lastErr = ""
	m.runCtx = runCtx
	m.runCancel = runCancel
	m.updatedAt = m.nowFn()

	useMediaControl := (backendCfg == "auto" || backendCfg == "media-control") && m.mc.Available()
	if useMediaControl {
		m.activeBackend = "media-control"
	} else {
		m.activeBackend = "applescript+hid"
		if backendCfg == "auto" && m.logger != nil {
			m.logger.Printf("media-control not found, falling back to AppleScript + HID media control")
		}
	}
	m.mu.Unlock()

	m.wg.Add(1)
	go m.runLoop(runCtx, backendCfg, useMediaControl)
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.mu.Lock()
	if !m.running && m.runCancel == nil {
		m.state = app.StateStopped
		m.updatedAt = m.nowFn()
		m.mu.Unlock()
		return nil
	}
	m.running = false
	m.state = app.StateStopping
	cancel := m.runCancel
	m.runCancel = nil
	m.updatedAt = m.nowFn()
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()

	stopped := StoppedState(m.nowFn())
	m.publishMu.Lock()
	m.current = stopped
	m.hasRawArtSum = false
	m.lastRawArtSum = [32]byte{}
	m.cachedArtHash = ""
	m.cachedArtMime = ""
	m.cachedArtData = ""
	m.publishMu.Unlock()

	pubCtx, pubCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pubCancel()
	m.publishState(pubCtx, stopped, true)

	m.mu.Lock()
	m.state = app.StateStopped
	m.activeBackend = ""
	m.updatedAt = m.nowFn()
	m.mu.Unlock()
	return nil
}

func (m *Module) Snapshot() app.ModuleSnapshot {
	m.mu.Lock()
	state := m.state
	lastErr := m.lastErr
	updatedAt := m.updatedAt
	activeBackend := m.activeBackend
	running := m.running
	m.mu.Unlock()

	m.publishMu.Lock()
	cur := ExtrapolateState(m.current, m.nowFn())
	m.publishMu.Unlock()

	summary := "Stopped"
	if running {
		if cur.Active && cur.Title != "" {
			if cur.Artist != "" {
				summary = fmt.Sprintf("%s: %s — %s", strings.ToUpper(cur.PlaybackState), cur.Title, cur.Artist)
			} else {
				summary = fmt.Sprintf("%s: %s", strings.ToUpper(cur.PlaybackState), cur.Title)
			}
		} else {
			summary = fmt.Sprintf("Idle (%s)", activeBackend)
		}
	}

	playLabel := "Play/Pause"
	if cur.Active && cur.PlaybackState == PlaybackPlaying {
		playLabel = "Pause"
	} else if cur.Active && cur.PlaybackState == PlaybackPaused {
		playLabel = "Play"
	}

	backendCfg := strings.ToLower(strings.TrimSpace(m.cfg.Media.Backend))
	if backendCfg == "" {
		backendCfg = config.DefaultMediaBackend
	}

	return app.ModuleSnapshot{
		ID:          m.ID(),
		DisplayName: m.DisplayName(),
		Description: m.Description(),
		Enabled:     running,
		State:       state,
		Summary:     summary,
		LastError:   lastErr,
		UpdatedAt:   updatedAt,
		Actions: []app.ActionDescriptor{
			{ID: "previous", Label: "Previous", Kind: "button"},
			{ID: "play_pause", Label: playLabel, Kind: "button"},
			{ID: "next", Label: "Next", Kind: "button"},
		},
		Details: ModuleDetails{
			Backend:               backendCfg,
			ActiveBackend:         activeBackend,
			MediaControlAvailable: m.mc.Available(),
			State:                 cur,
			StatesSent:            m.statesSent.Load(),
			CommandsReceived:      m.cmdsReceived.Load(),
			CommandsExecuted:      m.cmdsExecuted.Load(),
			CommandsRejected:      m.cmdsRejected.Load(),
		},
	}
}

func (m *Module) HandleAction(ctx context.Context, action string, params map[string]any) (any, error) {
	var posMs int64
	if raw, ok := params["position_ms"]; ok {
		switch v := raw.(type) {
		case float64:
			posMs = int64(v)
		case int64:
			posMs = v
		case int:
			posMs = int64(v)
		}
	}

	var cmdName string
	switch action {
	case CmdPlay, CmdPause, CmdPlayPause, CmdNext, CmdPrevious, CmdStop, CmdSeek, CmdSync:
		cmdName = action
	default:
		return nil, fmt.Errorf("unknown media action %q", action)
	}

	cmd := AudioMediaCommand{
		Type:        MsgTypeMediaCommand,
		RequestID:   fmt.Sprintf("local-%d", m.nowFn().UnixNano()),
		Command:     cmdName,
		PositionMs:  posMs,
		TimestampMs: m.nowFn().UnixMilli(),
	}
	if err := m.executeCommand(ctx, cmd); err != nil {
		return nil, err
	}
	return map[string]any{"executed": cmd.Command}, nil
}

func (m *Module) runLoop(ctx context.Context, backendCfg string, useMediaControl bool) {
	defer m.wg.Done()

	if useMediaControl {
		err := m.mc.Stream(ctx, func(st AudioMediaState) {
			m.onObservedState(ctx, st)
		})
		if ctx.Err() != nil {
			return
		}
		if backendCfg == "media-control" {
			m.setError(err)
			return
		}
		if m.logger != nil && err != nil {
			m.logger.Printf("media-control stream exited (%v), falling back to AppleScript + HID", err)
		}
		m.mu.Lock()
		m.activeBackend = "applescript+hid"
		m.updatedAt = m.nowFn()
		m.mu.Unlock()
	}

	m.pollAppleScriptLoop(ctx)
}

func (m *Module) pollAppleScriptLoop(ctx context.Context) {
	interval := m.cfg.Media.PollInterval.Duration
	if interval <= 0 {
		interval = config.DefaultMediaPollInterval
	}

	pollOnce := func() {
		queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		st, err := m.appleScript.Query(queryCtx)
		cancel()
		if err != nil {
			if ctx.Err() == nil && m.logger != nil {
				m.logger.Printf("media applescript query error: %v", err)
			}
			return
		}
		m.onObservedState(ctx, st)
	}

	pollOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollOnce()
		case <-m.pollNowCh:
			pollOnce()
		}
	}
}

func (m *Module) onObservedState(ctx context.Context, st AudioMediaState) {
	if st.Type == "" {
		st.Type = MsgTypeMediaState
	}
	if st.TimestampMs == 0 {
		st.TimestampMs = m.nowFn().UnixMilli()
	}
	st = m.normalizeObservedArtwork(st)
	m.publishState(ctx, st, false)
}

func (m *Module) normalizeObservedArtwork(st AudioMediaState) AudioMediaState {
	rawData := strings.TrimSpace(st.ArtworkData)
	rawMime := strings.TrimSpace(st.ArtworkMimeType)
	st.ArtworkData = ""
	st.ArtworkMimeType = ""

	if !st.Active || st.PlaybackState == PlaybackStopped || rawData == "" {
		st.ArtworkHash = ""
		m.publishMu.Lock()
		m.hasRawArtSum = false
		m.lastRawArtSum = [32]byte{}
		m.cachedArtHash = ""
		m.cachedArtMime = ""
		m.cachedArtData = ""
		m.publishMu.Unlock()
		return st
	}

	rawSum := sha256.Sum256([]byte(rawData))
	m.publishMu.Lock()
	if m.hasRawArtSum && m.lastRawArtSum == rawSum {
		st.ArtworkHash = m.cachedArtHash
		m.publishMu.Unlock()
		return st
	}
	m.publishMu.Unlock()

	processed, err := m.artworkFn(rawData, rawMime)
	if err != nil {
		if m.logger != nil {
			m.logger.Printf("media: process artwork warning: %v", err)
		}
		st.ArtworkHash = ""
		m.publishMu.Lock()
		m.hasRawArtSum = true
		m.lastRawArtSum = rawSum
		m.cachedArtHash = ""
		m.cachedArtMime = ""
		m.cachedArtData = ""
		m.publishMu.Unlock()
		return st
	}

	st.ArtworkHash = processed.Hash
	m.publishMu.Lock()
	m.hasRawArtSum = true
	m.lastRawArtSum = rawSum
	m.cachedArtHash = processed.Hash
	m.cachedArtMime = processed.MimeType
	m.cachedArtData = processed.Data
	m.publishMu.Unlock()
	return st
}

func (m *Module) publishCurrent(ctx context.Context, force bool) {
	m.publishMu.Lock()
	cur := ExtrapolateState(m.current, m.nowFn())
	m.publishMu.Unlock()
	m.publishState(ctx, cur, force)
}

func (m *Module) publishState(ctx context.Context, st AudioMediaState, force bool) {
	now := m.nowFn()
	m.publishMu.Lock()
	m.current = st
	shouldSend := force || ShouldPublishState(m.lastSent, m.hasSent, st, m.lastSentAt, now)
	wire := st
	includeArtwork := st.Active &&
		st.ArtworkHash != "" &&
		m.cachedArtHash == st.ArtworkHash &&
		m.cachedArtData != "" &&
		(force || !m.hasSent || st.ArtworkHash != m.lastSent.ArtworkHash)
	if includeArtwork {
		wire.ArtworkMimeType = m.cachedArtMime
		wire.ArtworkData = m.cachedArtData
	} else {
		wire.ArtworkMimeType = ""
		wire.ArtworkData = ""
	}
	m.publishMu.Unlock()

	if !shouldSend || m.bus == nil || !m.bus.Connected() {
		return
	}

	if _, err := m.bus.SendJSON(ctx, m.cfg.Peer.ServerUser.ToTurntf(), wire); err != nil {
		if m.logger != nil && ctx.Err() == nil {
			m.logger.Printf("publish audio_media_state error: %v", err)
		}
		return
	}

	m.publishMu.Lock()
	m.lastSent = st
	m.hasSent = true
	m.lastSentAt = now
	m.publishMu.Unlock()
	m.statesSent.Add(1)
}

func (m *Module) handleMediaCommand(ctx context.Context, pkt turntf.Packet, raw []byte) {
	m.cmdsReceived.Add(1)

	expected := m.cfg.Peer.ServerUser
	if pkt.Sender.NodeID != expected.NodeID || pkt.Sender.UserID != expected.UserID {
		m.cmdsRejected.Add(1)
		if m.logger != nil {
			m.logger.Printf("media: rejected audio_media_command from unauthorized sender %d:%d (want %d:%d)",
				pkt.Sender.NodeID, pkt.Sender.UserID, expected.NodeID, expected.UserID)
		}
		return
	}

	m.mu.Lock()
	running := m.running
	runCtx := m.runCtx
	m.mu.Unlock()
	if !running {
		return
	}

	cmd, err := ParseMediaCommand(raw)
	if err != nil {
		m.cmdsRejected.Add(1)
		if m.logger != nil {
			m.logger.Printf("media: invalid audio_media_command: %v", err)
		}
		return
	}

	if cmd.Command == CmdSync {
		if runCtx == nil {
			runCtx = context.Background()
		}
		// Dispatch asynchronously so SendPacket RPC never blocks turntf's readLoop.
		go func() {
			syncCtx, syncCancel := context.WithTimeout(runCtx, 5*time.Second)
			defer syncCancel()
			m.publishCurrent(syncCtx, true)
		}()
		m.cmdsExecuted.Add(1)
		if m.logger != nil {
			m.logger.Printf("media: executed remote command %s", cmd.Command)
		}
		return
	}

	execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := m.executeCommand(execCtx, cmd); err != nil {
		m.setError(err)
		if m.logger != nil {
			m.logger.Printf("media: execute %s failed: %v", cmd.Command, err)
		}
		return
	}
	m.cmdsExecuted.Add(1)
	if m.logger != nil {
		m.logger.Printf("media: executed remote command %s", cmd.Command)
	}
}

func (m *Module) executeCommand(ctx context.Context, cmd AudioMediaCommand) error {
	if cmd.Command == CmdSync {
		m.publishCurrent(ctx, true)
		return nil
	}

	backendCfg := strings.ToLower(strings.TrimSpace(m.cfg.Media.Backend))
	if backendCfg == "" {
		backendCfg = config.DefaultMediaBackend
	}

	if backendCfg != "applescript" && m.mc.Available() {
		err := m.mc.Execute(ctx, cmd)
		if err == nil {
			m.triggerPoll()
			return nil
		}
		if backendCfg == "media-control" {
			return err
		}
		if m.logger != nil {
			m.logger.Printf("media-control execute %s failed (%v), trying AppleScript/HID fallback", cmd.Command, err)
		}
	}

	handled, err := m.appleScript.Execute(ctx, cmd)
	if handled {
		if err == nil {
			m.triggerPoll()
		}
		return err
	}

	return m.executeHIDFallback(cmd)
}

func (m *Module) executeHIDFallback(cmd AudioMediaCommand) error {
	m.publishMu.Lock()
	cur := m.current
	m.publishMu.Unlock()

	switch cmd.Command {
	case CmdPlayPause:
		return m.hid.SendMediaKey(MediaKeyPlayPause)
	case CmdPlay:
		if cur.Active && cur.PlaybackState == PlaybackPlaying {
			return nil
		}
		return m.hid.SendMediaKey(MediaKeyPlayPause)
	case CmdPause, CmdStop:
		if cur.Active && cur.PlaybackState != PlaybackPlaying {
			return nil
		}
		return m.hid.SendMediaKey(MediaKeyPlayPause)
	case CmdNext:
		return m.hid.SendMediaKey(MediaKeyNext)
	case CmdPrevious:
		return m.hid.SendMediaKey(MediaKeyPrevious)
	case CmdSeek:
		return errors.New("seek is not supported by HID media key fallback; install media-control")
	default:
		return fmt.Errorf("unsupported command %q", cmd.Command)
	}
}

func (m *Module) triggerPoll() {
	select {
	case m.pollNowCh <- struct{}{}:
	default:
	}
}

func (m *Module) setError(err error) {
	if err == nil {
		return
	}
	m.mu.Lock()
	m.lastErr = err.Error()
	m.updatedAt = m.nowFn()
	m.mu.Unlock()
}
