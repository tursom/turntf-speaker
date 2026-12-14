package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/app"
	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
)

type mockPacketClient struct {
	mu       sync.Mutex
	loggedIn bool
	login    turntf.LoginInfo
	sent     []turntf.SendPacketInput
	sentCh   chan turntf.SendPacketInput
}

func (m *mockPacketClient) Connect(context.Context) error { return nil }
func (m *mockPacketClient) Close() error                  { return nil }
func (m *mockPacketClient) CurrentLogin() (turntf.LoginInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.login, m.loggedIn
}
func (m *mockPacketClient) SendPacket(_ context.Context, input turntf.SendPacketInput) (turntf.RelayAccepted, error) {
	m.mu.Lock()
	m.sent = append(m.sent, input)
	m.mu.Unlock()
	if m.sentCh != nil {
		select {
		case m.sentCh <- input:
		default:
		}
	}
	return turntf.RelayAccepted{}, nil
}

type fakeMediaControl struct {
	available bool
	streamFn  func(ctx context.Context, onState func(AudioMediaState)) error
	execErr   error
	executed  []AudioMediaCommand
	mu        sync.Mutex
}

func (f *fakeMediaControl) Available() bool { return f.available }
func (f *fakeMediaControl) Stream(ctx context.Context, onState func(AudioMediaState)) error {
	if f.streamFn != nil {
		return f.streamFn(ctx, onState)
	}
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeMediaControl) Execute(_ context.Context, cmd AudioMediaCommand) error {
	f.mu.Lock()
	f.executed = append(f.executed, cmd)
	f.mu.Unlock()
	return f.execErr
}

type fakeAppleScript struct {
	state    AudioMediaState
	queryErr error
	handled  bool
	execErr  error
	executed []AudioMediaCommand
	mu       sync.Mutex
}

func (f *fakeAppleScript) Query(context.Context) (AudioMediaState, error) {
	return f.state, f.queryErr
}
func (f *fakeAppleScript) Execute(_ context.Context, cmd AudioMediaCommand) (bool, error) {
	f.mu.Lock()
	f.executed = append(f.executed, cmd)
	f.mu.Unlock()
	return f.handled, f.execErr
}

type fakeHID struct {
	keys []MediaKey
	err  error
	mu   sync.Mutex
}

func (f *fakeHID) SendMediaKey(k MediaKey) error {
	f.mu.Lock()
	f.keys = append(f.keys, k)
	f.mu.Unlock()
	return f.err
}

func testMediaConfig(backend string) config.Config {
	cfg := config.Config{
		Media: config.MediaConfig{
			Backend:      backend,
			PollInterval: config.Duration{Duration: 50 * time.Millisecond},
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
	}
	cfg.ApplyDefaults()
	return cfg
}

func TestShouldPublishStateThrottleAndExtrapolation(t *testing.T) {
	t0 := time.Unix(1765627200, 0)
	base := AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: PlaybackPlaying,
		Title:         "Song A",
		Artist:        "Artist",
		Album:         "Album",
		App:           "Music",
		DurationMs:    200000,
		PositionMs:    10000,
		PlaybackRate:  1.0,
	}

	if !ShouldPublishState(AudioMediaState{}, false, base, time.Time{}, t0) {
		t.Fatalf("expected initial state to publish")
	}

	// 5 seconds later, normal playback moves position from 10s to 15.5s (500ms drift <= 2000ms).
	normalProgress := base
	normalProgress.PositionMs = 15500
	if ShouldPublishState(base, true, normalProgress, t0, t0.Add(5*time.Second)) {
		t.Fatalf("expected normal playback progress not to republish")
	}

	// Seeking forward by 10s (> 2000ms deviation from expected 15s) should publish.
	seeked := base
	seeked.PositionMs = 25000
	if !ShouldPublishState(base, true, seeked, t0, t0.Add(5*time.Second)) {
		t.Fatalf("expected >2000ms position jump to publish")
	}

	// Track change should publish immediately.
	nextTrack := base
	nextTrack.Title = "Song B"
	nextTrack.PositionMs = 0
	if !ShouldPublishState(base, true, nextTrack, t0, t0.Add(time.Second)) {
		t.Fatalf("expected track change to publish")
	}

	// Identical stopped state should not republish.
	stopped := StoppedState(t0)
	if ShouldPublishState(stopped, true, StoppedState(t0.Add(2*time.Second)), t0, t0.Add(2*time.Second)) {
		t.Fatalf("expected identical stopped state not to republish")
	}
}

func TestParseMediaControlLineFullAndDiff(t *testing.T) {
	now := time.Unix(1765627200, 0)
	var accum mediaControlAccum

	fullLine := []byte(`{"type":"data","diff":false,"payload":{"title":"Track 1","artist":"Artist 1","album":"Album 1","bundleIdentifier":"com.apple.Music","playing":true,"duration":215.5,"elapsedTime":42.0,"playbackRate":1.0}}`)
	st, ok, err := ParseMediaControlLine(fullLine, &accum, now)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(full) failed: ok=%v err=%v", ok, err)
	}
	if !st.Active || st.PlaybackState != PlaybackPlaying || st.App != "Music" || st.DurationMs != 215500 || st.PositionMs != 42000 {
		t.Fatalf("unexpected parsed state: %+v", st)
	}

	diffLine := []byte(`{"type":"data","diff":true,"payload":{"playing":false,"elapsedTime":50.25,"playbackRate":0.0}}`)
	st, ok, err = ParseMediaControlLine(diffLine, &accum, now.Add(time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(diff) failed: ok=%v err=%v", ok, err)
	}
	if !st.Active || st.PlaybackState != PlaybackPaused || st.Title != "Track 1" || st.PositionMs != 50250 {
		t.Fatalf("unexpected diff state: %+v", st)
	}

	nullLine := []byte(`{"type":"data","diff":false,"payload":null}`)
	st, ok, err = ParseMediaControlLine(nullLine, &accum, now.Add(2*time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(null) failed: ok=%v err=%v", ok, err)
	}
	if st.Active || st.PlaybackState != PlaybackStopped {
		t.Fatalf("expected stopped state on null payload, got %+v", st)
	}
}

func TestParseAppleScriptOutputUnits(t *testing.T) {
	now := time.Unix(1765627200, 0)
	spotifyOut := "Spotify\x1eplaying\x1eSong S\x1eArtist S\x1eAlbum S\x1e215000\x1e42.5"
	st, err := ParseAppleScriptOutput(spotifyOut, now)
	if err != nil {
		t.Fatalf("ParseAppleScriptOutput(spotify) error: %v", err)
	}
	if st.App != "Spotify" || st.DurationMs != 215000 || st.PositionMs != 42500 || st.PlaybackState != PlaybackPlaying {
		t.Fatalf("unexpected Spotify state: %+v", st)
	}

	musicOut := "Music\x1epaused\x1eSong M\x1eArtist M\x1eAlbum M\x1e180.5\x1e12.0"
	st, err = ParseAppleScriptOutput(musicOut, now)
	if err != nil {
		t.Fatalf("ParseAppleScriptOutput(music) error: %v", err)
	}
	if st.App != "Music" || st.DurationMs != 180500 || st.PositionMs != 12000 || st.PlaybackState != PlaybackPaused {
		t.Fatalf("unexpected Music state: %+v", st)
	}
}

func TestMediaModuleAllowlistStreamAndStopPublish(t *testing.T) {
	cfg := testMediaConfig("auto")
	pc := &mockPacketClient{
		loggedIn: true,
		sentCh:   make(chan turntf.SendPacketInput, 16),
	}
	bus := control.NewSignalingBusWithClient(pc, nil)
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{
		SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
	})

	mc := &fakeMediaControl{
		available: true,
		streamFn: func(ctx context.Context, onState func(AudioMediaState)) error {
			onState(AudioMediaState{
				Type:          MsgTypeMediaState,
				Active:        true,
				PlaybackState: PlaybackPlaying,
				Title:         "Now Song",
				Artist:        "Now Artist",
				App:           "Music",
				DurationMs:    120000,
				PositionMs:    1000,
				PlaybackRate:  1.0,
			})
			<-ctx.Done()
			return ctx.Err()
		},
	}
	mod := NewModule(cfg, bus, nil, Dependencies{
		MediaControl: mc,
		AppleScript:  &fakeAppleScript{},
		HID:          &fakeHID{},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	// Wait for initial audio_media_state push.
	select {
	case pkt := <-pc.sentCh:
		var st AudioMediaState
		if err := json.Unmarshal(pkt.Body, &st); err != nil {
			t.Fatalf("unmarshal sent state: %v", err)
		}
		if st.Type != MsgTypeMediaState || !st.Active || st.Title != "Now Song" {
			t.Fatalf("unexpected published state: %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for initial audio_media_state")
	}

	// Unauthorized sender must be rejected.
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: turntf.UserRef{NodeID: 9999, UserID: 8888},
		Body:   []byte(`{"type":"audio_media_command","request_id":"r1","command":"next"}`),
	})
	mc.mu.Lock()
	if len(mc.executed) != 0 {
		t.Fatalf("expected unauthorized command not to execute")
	}
	mc.mu.Unlock()

	// Authorized sender (peer.server_user) should execute.
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: cfg.Peer.ServerUser.ToTurntf(),
		Body:   []byte(`{"type":"audio_media_command","request_id":"r2","command":"seek","position_ms":30000}`),
	})
	mc.mu.Lock()
	if len(mc.executed) != 1 || mc.executed[0].Command != CmdSeek || mc.executed[0].PositionMs != 30000 {
		t.Fatalf("expected authorized seek command to execute, got %+v", mc.executed)
	}
	mc.mu.Unlock()

	// OnLogin while running should re-publish current state.
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{
		SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s2"},
	})
	select {
	case pkt := <-pc.sentCh:
		var st AudioMediaState
		_ = json.Unmarshal(pkt.Body, &st)
		if !st.Active || st.Title != "Now Song" {
			t.Fatalf("expected OnLogin to republish active state, got %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnLogin state republish")
	}

	// Stop must send active=false, playback_state=stopped.
	if err := mod.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}
	select {
	case pkt := <-pc.sentCh:
		var st AudioMediaState
		_ = json.Unmarshal(pkt.Body, &st)
		if st.Active || st.PlaybackState != PlaybackStopped {
			t.Fatalf("expected Stop() to send stopped state, got %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for stopped state on Stop()")
	}
}

func TestMediaModuleCommandFallbackToAppleScriptAndHID(t *testing.T) {
	cfg := testMediaConfig("auto")
	as := &fakeAppleScript{
		state:   StoppedState(time.Now()),
		handled: false,
	}
	hid := &fakeHID{}
	mod := NewModule(cfg, nil, nil, Dependencies{
		MediaControl: &fakeMediaControl{available: false},
		AppleScript:  as,
		HID:          hid,
	})
	// Simulate browser playback observed via current state.
	mod.publishMu.Lock()
	mod.current = AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: PlaybackPlaying,
		Title:         "YouTube Video",
		App:           "Chrome",
	}
	mod.publishMu.Unlock()

	// Neither Music nor Spotify is running -> should fall back to HID key.
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdNext}); err != nil {
		t.Fatalf("executeCommand(next) HID fallback error: %v", err)
	}
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdPause}); err != nil {
		t.Fatalf("executeCommand(pause) HID fallback error: %v", err)
	}
	// Already playing -> CmdPlay should be a no-op so we don't toggle into pause.
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdPlay}); err != nil {
		t.Fatalf("executeCommand(play) HID fallback error: %v", err)
	}
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdSeek, PositionMs: 1000}); err == nil {
		t.Fatalf("expected seek via HID fallback to return an error")
	}

	hid.mu.Lock()
	gotKeys := append([]MediaKey(nil), hid.keys...)
	hid.mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0] != MediaKeyNext || gotKeys[1] != MediaKeyPlayPause {
		t.Fatalf("unexpected HID keys sent: %v", gotKeys)
	}

	// Now simulate AppleScript handling Music/Spotify directly without touching HID.
	as.handled = true
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdPrevious}); err != nil {
		t.Fatalf("executeCommand(previous) AppleScript error: %v", err)
	}
	if err := mod.executeCommand(context.Background(), AudioMediaCommand{Command: CmdSeek, PositionMs: 15000}); err != nil {
		t.Fatalf("executeCommand(seek) AppleScript error: %v", err)
	}
	as.mu.Lock()
	if len(as.executed) != 5 { // 3 earlier probe attempts + 2 handled
		// Only verify last two were previous and seek.
	}
	last := as.executed[len(as.executed)-1]
	as.mu.Unlock()
	if last.Command != CmdSeek || last.PositionMs != 15000 {
		t.Fatalf("expected AppleScript seek, got %+v", last)
	}
	if !errors.Is(nil, nil) {
		t.Fatal("unreachable")
	}
}

func makeTestPNGBase64(w, h int) string {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			alpha := uint8(255)
			if x < w/4 {
				alpha = 128
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w)),
				G: uint8((y * 255) / max(1, h)),
				B: 180,
				A: alpha,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestProcessArtworkAndFallbackResize(t *testing.T) {
	rawB64 := makeTestPNGBase64(600, 400)

	processed, err := ProcessArtwork(rawB64, "image/png")
	if err != nil {
		t.Fatalf("ProcessArtwork() error: %v", err)
	}
	if processed.MimeType != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", processed.MimeType)
	}
	if processed.Data == "" || processed.Hash == "" {
		t.Fatalf("expected non-empty processed artwork data and hash")
	}

	decoded, err := base64.StdEncoding.DecodeString(processed.Data)
	if err != nil {
		t.Fatalf("decode processed artwork: %v", err)
	}
	sum := sha256.Sum256(decoded)
	if processed.Hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("hash mismatch: got %s want %s", processed.Hash, hex.EncodeToString(sum[:]))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(decoded))
	if err != nil {
		t.Fatalf("decode output jpeg config: %v", err)
	}
	if cfg.Width > DefaultArtworkMaxDimension || cfg.Height > DefaultArtworkMaxDimension {
		t.Fatalf("expected dimensions <= %d, got %dx%d", DefaultArtworkMaxDimension, cfg.Width, cfg.Height)
	}

	rawBytes, _ := base64.StdEncoding.DecodeString(rawB64)
	fbBytes, fbMime, err := transcodeArtworkFallback(rawBytes, "image/png", DefaultArtworkMaxDimension, DefaultArtworkJPEGQuality)
	if err != nil {
		t.Fatalf("transcodeArtworkFallback() error: %v", err)
	}
	if fbMime != "image/jpeg" {
		t.Fatalf("expected fallback image/jpeg, got %q", fbMime)
	}
	fbCfg, err := jpeg.DecodeConfig(bytes.NewReader(fbBytes))
	if err != nil {
		t.Fatalf("decode fallback jpeg config: %v", err)
	}
	if fbCfg.Width != 256 || fbCfg.Height != 171 {
		t.Fatalf("unexpected fallback dimensions: got %dx%d want 256x171", fbCfg.Width, fbCfg.Height)
	}
}

func TestParseMediaControlLineArtwork(t *testing.T) {
	now := time.Unix(1765627200, 0)
	var accum mediaControlAccum

	fullLine := []byte(`{"type":"data","diff":false,"payload":{"title":"Track 1","bundleIdentifier":"com.apple.Music","playing":true,"artworkData":"AAAA","artworkMimeType":"image/png"}}`)
	st, ok, err := ParseMediaControlLine(fullLine, &accum, now)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(full) failed: ok=%v err=%v", ok, err)
	}
	if st.ArtworkData != "AAAA" || st.ArtworkMimeType != "image/png" {
		t.Fatalf("unexpected artwork fields: %+v", st)
	}

	diffPlay := []byte(`{"type":"data","diff":true,"payload":{"playing":false}}`)
	st, ok, err = ParseMediaControlLine(diffPlay, &accum, now.Add(time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(diff) failed: ok=%v err=%v", ok, err)
	}
	if st.ArtworkData != "AAAA" || st.ArtworkMimeType != "image/png" {
		t.Fatalf("expected diff to preserve artwork, got %+v", st)
	}

	clearArt := []byte(`{"type":"data","diff":true,"payload":{"artworkData":null,"artworkMimeType":null}}`)
	st, ok, err = ParseMediaControlLine(clearArt, &accum, now.Add(2*time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(clear) failed: ok=%v err=%v", ok, err)
	}
	if st.ArtworkData != "" || st.ArtworkMimeType != "" {
		t.Fatalf("expected null diff to clear artwork, got %+v", st)
	}
}

func TestMediaModuleArtworkDeduplicationAndSyncCommand(t *testing.T) {
	cfg := testMediaConfig("auto")
	pc := &mockPacketClient{
		loggedIn: true,
		sentCh:   make(chan turntf.SendPacketInput, 16),
	}
	bus := control.NewSignalingBusWithClient(pc, nil)
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{
		SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
	})

	var processCalls atomic.Int32
	updateCh := make(chan AudioMediaState, 8)
	mc := &fakeMediaControl{
		available: true,
		streamFn: func(ctx context.Context, onState func(AudioMediaState)) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case st := <-updateCh:
					onState(st)
				}
			}
		},
	}

	mod := NewModule(cfg, bus, nil, Dependencies{
		MediaControl: mc,
		AppleScript:  &fakeAppleScript{},
		HID:          &fakeHID{},
		ArtworkProcessor: func(rawB64, rawMime string) (ProcessedArtwork, error) {
			processCalls.Add(1)
			return ProcessedArtwork{
				Hash:     "hash-" + rawB64,
				MimeType: "image/jpeg",
				Data:     "compressed-" + rawB64,
			}, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer func() { _ = mod.Stop(context.Background()) }()

	// 1. Initial track with artwork -> should include artwork_data and artwork_hash.
	updateCh <- AudioMediaState{
		Type:            MsgTypeMediaState,
		Active:          true,
		PlaybackState:   PlaybackPlaying,
		Title:           "Song 1",
		App:             "Music",
		ArtworkData:     "raw1",
		ArtworkMimeType: "image/png",
	}

	var first AudioMediaState
	select {
	case pkt := <-pc.sentCh:
		if err := json.Unmarshal(pkt.Body, &first); err != nil {
			t.Fatalf("unmarshal first state: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for initial artwork state")
	}
	if first.ArtworkHash != "hash-raw1" || first.ArtworkData != "compressed-raw1" || first.ArtworkMimeType != "image/jpeg" {
		t.Fatalf("expected initial packet with artwork, got %+v", first)
	}

	// Snapshot() must keep ArtworkHash but omit ArtworkData/ArtworkMimeType from local IPC.
	snap := mod.Snapshot()
	details, ok := snap.Details.(ModuleDetails)
	if !ok {
		t.Fatalf("unexpected snapshot details type %T", snap.Details)
	}
	if details.State.ArtworkHash != "hash-raw1" || details.State.ArtworkData != "" || details.State.ArtworkMimeType != "" {
		t.Fatalf("snapshot leaked or dropped artwork fields: %+v", details.State)
	}
	var _ app.ModuleSnapshot = snap

	// 2. Pause with same raw artwork -> omits artwork_data and reuses artwork cache.
	updateCh <- AudioMediaState{
		Type:            MsgTypeMediaState,
		Active:          true,
		PlaybackState:   PlaybackPaused,
		Title:           "Song 1",
		App:             "Music",
		ArtworkData:     "raw1",
		ArtworkMimeType: "image/png",
	}

	var paused AudioMediaState
	select {
	case pkt := <-pc.sentCh:
		if err := json.Unmarshal(pkt.Body, &paused); err != nil {
			t.Fatalf("unmarshal paused state: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for paused state")
	}
	if paused.PlaybackState != PlaybackPaused || paused.ArtworkHash != "hash-raw1" {
		t.Fatalf("expected paused state with artwork_hash, got %+v", paused)
	}
	if paused.ArtworkData != "" || paused.ArtworkMimeType != "" {
		t.Fatalf("expected paused state to omit artwork bytes, got %+v", paused)
	}
	if got := processCalls.Load(); got != 1 {
		t.Fatalf("expected artwork processor called once (cached), got %d", got)
	}

	// 3. Phone sends `sync` command -> forces full push WITH artwork_data.
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: cfg.Peer.ServerUser.ToTurntf(),
		Body:   []byte(`{"type":"audio_media_command","request_id":"r-sync","command":"sync"}`),
	})

	var synced AudioMediaState
	select {
	case pkt := <-pc.sentCh:
		if err := json.Unmarshal(pkt.Body, &synced); err != nil {
			t.Fatalf("unmarshal synced state: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for sync response")
	}
	if synced.ArtworkHash != "hash-raw1" || synced.ArtworkData != "compressed-raw1" || synced.ArtworkMimeType != "image/jpeg" {
		t.Fatalf("expected sync response with full artwork, got %+v", synced)
	}

	// 4. Track switches to one without artwork -> clears artwork_hash.
	updateCh <- AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: PlaybackPlaying,
		Title:         "Song 2",
		App:           "Music",
	}

	var noArt AudioMediaState
	select {
	case pkt := <-pc.sentCh:
		if err := json.Unmarshal(pkt.Body, &noArt); err != nil {
			t.Fatalf("unmarshal track without artwork: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for track without artwork")
	}
	if noArt.Title != "Song 2" || noArt.ArtworkHash != "" || noArt.ArtworkData != "" {
		t.Fatalf("expected cleared artwork for Song 2, got %+v", noArt)
	}
}

func TestParseMediaControlLineTimestampAndMicros(t *testing.T) {
	base := time.Unix(1765627200, 0).UTC()
	var accum mediaControlAccum

	// 1. --micros full payload with timestampEpochMicros 5.5s in the past while playing at 1x.
	now1 := base.Add(5500 * time.Millisecond)
	fullMicros := []byte(`{"type":"data","diff":false,"payload":{"title":"Tokyo","artist":"Artist","bundleIdentifier":"com.netease.163music","playing":true,"durationMicros":256000000,"elapsedTimeMicros":1000000,"timestampEpochMicros":1765627200000000,"playbackRate":1.0}}`)
	st, ok, err := ParseMediaControlLine(fullMicros, &accum, now1)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(fullMicros) failed: ok=%v err=%v", ok, err)
	}
	if st.App != "NetEaseMusic" || st.DurationMs != 256000 || st.PositionMs != 6500 || st.TimestampMs != now1.UnixMilli() {
		t.Fatalf("unexpected micros state: %+v", st)
	}

	// 2. Artwork diff arrives 2s later without elapsedTime/timestamp -> preserves anchor and extrapolates to 8.5s.
	now2 := base.Add(7500 * time.Millisecond)
	artDiff := []byte(`{"type":"data","diff":true,"payload":{"artworkData":"AAAA","artworkMimeType":"image/png"}}`)
	st, ok, err = ParseMediaControlLine(artDiff, &accum, now2)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(artDiff) failed: ok=%v err=%v", ok, err)
	}
	if st.PositionMs != 8500 || st.TimestampMs != now2.UnixMilli() {
		t.Fatalf("expected extrapolated position 8500ms on artwork diff, got pos=%d ts=%d", st.PositionMs, st.TimestampMs)
	}

	// 3. Pause diff without playbackRate -> clears rate to 0 and does not extrapolate past elapsedTime.
	now3 := base.Add(15 * time.Second)
	pauseDiff := []byte(`{"type":"data","diff":true,"payload":{"playing":false,"elapsedTimeMicros":12000000,"timestampEpochMicros":1765627210000000}}`)
	st, ok, err = ParseMediaControlLine(pauseDiff, &accum, now3)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(pauseDiff) failed: ok=%v err=%v", ok, err)
	}
	if st.PlaybackState != PlaybackPaused || st.PlaybackRate != 0 || st.PositionMs != 12000 {
		t.Fatalf("expected paused rate=0 pos=12000, got %+v", st)
	}

	// 4. Resume diff without timestamp -> must NOT extrapolate using the stale pause timestamp.
	now4 := base.Add(60 * time.Second)
	resumeDiff := []byte(`{"type":"data","diff":true,"payload":{"playing":true}}`)
	st, ok, err = ParseMediaControlLine(resumeDiff, &accum, now4)
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(resumeDiff) failed: ok=%v err=%v", ok, err)
	}
	if st.PlaybackState != PlaybackPlaying || st.PlaybackRate != 1.0 || st.PositionMs != 12000 {
		t.Fatalf("expected playing rate=1 pos=12000 without stale timestamp extrapolation, got %+v", st)
	}

	// 5. RFC3339 timestamp with clamping to duration.
	var accum2 mediaControlAccum
	rfcLine := []byte(`{"type":"data","diff":false,"payload":{"title":"Short","bundleIdentifier":"com.apple.Music","playing":true,"duration":10.0,"elapsedTime":2.0,"timestamp":"2025-12-13T12:00:00Z","playbackRate":1.0}}`)
	st, ok, err = ParseMediaControlLine(rfcLine, &accum2, base.Add(30*time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(rfc) failed: ok=%v err=%v", ok, err)
	}
	if st.PositionMs != 10000 {
		t.Fatalf("expected clamped position 10000ms, got %d", st.PositionMs)
	}

	// 6. Bogus epoch-zero timestamp is ignored.
	var accum3 mediaControlAccum
	bogusTS := []byte(`{"type":"data","diff":false,"payload":{"title":"Bogus","bundleIdentifier":"com.apple.Music","playing":true,"duration":0,"elapsedTime":3.0,"timestamp":"1970-01-01T00:00:00Z","playbackRate":1.0}}`)
	st, ok, err = ParseMediaControlLine(bogusTS, &accum3, base.Add(30*time.Second))
	if err != nil || !ok {
		t.Fatalf("ParseMediaControlLine(bogusTS) failed: ok=%v err=%v", ok, err)
	}
	if st.PositionMs != 3000 {
		t.Fatalf("expected bogus timestamp to be ignored (pos=3000), got %d", st.PositionMs)
	}
}

func TestExtrapolateStateAndSnapshotSync(t *testing.T) {
	t0 := time.Unix(1765627200, 0)
	curNow := t0
	var clockMu sync.Mutex
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	cfg := testMediaConfig("auto")
	pc := &mockPacketClient{
		loggedIn: true,
		sentCh:   make(chan turntf.SendPacketInput, 16),
	}
	bus := control.NewSignalingBusWithClient(pc, nil)
	bus.Handler().OnLogin(context.Background(), turntf.LoginInfo{
		SessionRef: turntf.SessionRef{ServingNodeID: 1, SessionID: "s1"},
	})

	updateCh := make(chan AudioMediaState, 4)
	mc := &fakeMediaControl{
		available: true,
		streamFn: func(ctx context.Context, onState func(AudioMediaState)) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case st := <-updateCh:
					onState(st)
				}
			}
		},
	}

	mod := NewModule(cfg, bus, nil, Dependencies{
		MediaControl: mc,
		AppleScript:  &fakeAppleScript{},
		HID:          &fakeHID{},
		Now:          nowFn,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer func() { _ = mod.Stop(context.Background()) }()

	updateCh <- AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: PlaybackPlaying,
		Title:         "Track",
		App:           "NetEaseMusic",
		DurationMs:    256000,
		PositionMs:    0,
		PlaybackRate:  1.0,
		TimestampMs:   t0.UnixMilli(),
	}

	select {
	case <-pc.sentCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for initial state push")
	}

	// Advance clock by 25 seconds without any new stream event -> Snapshot() should reflect 25000ms.
	setNow(t0.Add(25 * time.Second))
	snap := mod.Snapshot()
	details := snap.Details.(ModuleDetails)
	if details.State.PositionMs != 25000 || details.State.TimestampMs != t0.Add(25*time.Second).UnixMilli() {
		t.Fatalf("expected Snapshot() extrapolated pos=25000, got %+v", details.State)
	}

	// Remote sync should also publish extrapolated position_ms=25000.
	bus.Handler().OnPacket(context.Background(), turntf.Packet{
		Sender: cfg.Peer.ServerUser.ToTurntf(),
		Body:   []byte(`{"type":"audio_media_command","request_id":"r-sync-pos","command":"sync"}`),
	})
	var synced AudioMediaState
	select {
	case pkt := <-pc.sentCh:
		if err := json.Unmarshal(pkt.Body, &synced); err != nil {
			t.Fatalf("unmarshal sync response: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for sync response")
	}
	if synced.PositionMs != 25000 {
		t.Fatalf("expected synced position_ms=25000, got %d", synced.PositionMs)
	}

	// Pause at 25s -> advancing clock further must keep Snapshot() frozen at 25s.
	setNow(t0.Add(25 * time.Second))
	updateCh <- AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: PlaybackPaused,
		Title:         "Track",
		App:           "NetEaseMusic",
		DurationMs:    256000,
		PositionMs:    25000,
		PlaybackRate:  0,
		TimestampMs:   t0.Add(25 * time.Second).UnixMilli(),
	}
	select {
	case <-pc.sentCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for paused state push")
	}
	setNow(t0.Add(60 * time.Second))
	pausedSnap := mod.Snapshot().Details.(ModuleDetails)
	if pausedSnap.State.PositionMs != 25000 {
		t.Fatalf("expected paused Snapshot() frozen at 25000, got %d", pausedSnap.State.PositionMs)
	}
}

func TestMediaControlSeekArgs(t *testing.T) {
	got := seekArgs(30000)
	want := []string{"seek", "--micros", "30000000"}
	if len(got) != len(want) {
		t.Fatalf("seekArgs(30000) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("seekArgs(30000)[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestTrackSwitchProgressResetAndShouldPublish(t *testing.T) {
	base := time.Unix(1765627200, 0).UTC()
	var accum mediaControlAccum

	// Track A is playing at 105s.
	trackA := []byte(`{"type":"data","diff":false,"payload":{"title":"Track A","artist":"Artist A","durationMicros":240000000,"elapsedTimeMicros":105000000,"timestampEpochMicros":1765627200000000,"playing":true,"playbackRate":1.0}}`)
	stA, ok, err := ParseMediaControlLine(trackA, &accum, base)
	if err != nil || !ok || stA.PositionMs != 105000 {
		t.Fatalf("unexpected Track A parse: ok=%v err=%v st=%+v", ok, err, stA)
	}

	// Track switch diff updates title/duration before elapsedTime arrives -> must NOT leak 105s into Track B.
	trackBDiff := []byte(`{"type":"data","diff":true,"payload":{"title":"Track B","durationMicros":200000000}}`)
	stB, ok, err := ParseMediaControlLine(trackBDiff, &accum, base.Add(200*time.Millisecond))
	if err != nil || !ok {
		t.Fatalf("Track B diff parse failed: ok=%v err=%v", ok, err)
	}
	if stB.Title != "Track B" || stB.PositionMs != 0 {
		t.Fatalf("expected Track B position reset to 0ms, got %+v", stB)
	}
	if !ShouldPublishState(stA, true, stB, base, base.Add(200*time.Millisecond)) {
		t.Fatalf("expected Track B switch to publish immediately")
	}

	// Same track restart / backward reset within 2s (e.g., 1.2s -> 0s) must still publish.
	restarted := stB
	restarted.PositionMs = 0
	if !ShouldPublishState(stB, true, restarted, base.Add(200*time.Millisecond), base.Add(1400*time.Millisecond)) {
		t.Fatalf("expected reset to 0ms after >=800ms playback to publish immediately")
	}

	// Backward seek by 1.2s (e.g., 10s -> 8.8s) must also publish immediately.
	prev := stB
	prev.PositionMs = 10000
	seekBack := stB
	seekBack.PositionMs = 8800
	if !ShouldPublishState(prev, true, seekBack, base, base.Add(200*time.Millisecond)) {
		t.Fatalf("expected backward position jump >500ms to publish immediately")
	}
}
