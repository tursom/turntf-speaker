package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// MediaControlBackend observes Now Playing and dispatches control commands via `media-control`.
type MediaControlBackend struct {
	BinaryPath string
	Logger     Logger
}

func (m *MediaControlBackend) ResolveBinary() (string, error) {
	bin := strings.TrimSpace(m.BinaryPath)
	if bin != "" {
		return exec.LookPath(bin)
	}
	if p, err := exec.LookPath("media-control"); err == nil {
		return p, nil
	}
	for _, candidate := range []string{"/opt/homebrew/bin/media-control", "/usr/local/bin/media-control"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("media-control executable not found in PATH or Homebrew directories")
}

func (m *MediaControlBackend) Stream(ctx context.Context, onState func(AudioMediaState)) error {
	bin, err := m.ResolveBinary()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "stream", "--micros")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("media-control stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start media-control stream: %w", err)
	}

	accum := make(mediaControlAccum)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		state, ok, parseErr := ParseMediaControlLine(line, &accum, time.Now())
		if parseErr != nil {
			if m.Logger != nil {
				m.Logger.Printf("media-control parse warning: %v", parseErr)
			}
			continue
		}
		if ok && onState != nil {
			onState(state)
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if scanErr != nil {
		return fmt.Errorf("read media-control stream: %w", scanErr)
	}
	if waitErr != nil {
		errMsg := strings.TrimSpace(stderrBuf.String())
		if errMsg != "" {
			return fmt.Errorf("media-control stream exited: %w (%s)", waitErr, errMsg)
		}
		return fmt.Errorf("media-control stream exited: %w", waitErr)
	}
	return errors.New("media-control stream exited unexpectedly")
}

func (m *MediaControlBackend) Execute(ctx context.Context, cmd AudioMediaCommand) error {
	bin, err := m.ResolveBinary()
	if err != nil {
		return err
	}
	switch cmd.Command {
	case CmdPlay:
		return runMediaControlCmd(ctx, bin, "play")
	case CmdPause:
		return runMediaControlCmd(ctx, bin, "pause")
	case CmdPlayPause:
		return runMediaControlCmd(ctx, bin, "toggle-play-pause")
	case CmdNext:
		return runMediaControlCmd(ctx, bin, "next-track")
	case CmdPrevious:
		return runMediaControlCmd(ctx, bin, "previous-track")
	case CmdStop:
		if err := runMediaControlCmd(ctx, bin, "stop"); err == nil {
			return nil
		}
		return runMediaControlCmd(ctx, bin, "pause")
	case CmdSeek:
		// ungive/media-control seek expects seconds by default, or microseconds with --micros.
		return runMediaControlCmd(ctx, bin, seekArgs(cmd.PositionMs)...)
	default:
		return fmt.Errorf("unsupported command %q", cmd.Command)
	}
}

func seekArgs(positionMs int64) []string {
	micros := positionMs * 1000
	return []string{"seek", "--micros", strconv.FormatInt(micros, 10)}
}

func runMediaControlCmd(ctx context.Context, bin string, args ...string) error {
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("media-control %s: %w (%s)", strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("media-control %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

type mediaControlAccum map[string]json.RawMessage

type mediaControlEnvelope struct {
	Type    string                     `json:"type"`
	Diff    bool                       `json:"diff"`
	Payload map[string]json.RawMessage `json:"payload"`
}

type mediaControlPayload struct {
	Title                string       `json:"title"`
	Artist               string       `json:"artist"`
	Album                string       `json:"album"`
	BundleIdentifier     string       `json:"bundleIdentifier"`
	Application          string       `json:"app"`
	Playing              *bool        `json:"playing"`
	PlaybackState        string       `json:"playbackState"`
	State                string       `json:"state"`
	Duration             *float64     `json:"duration"`
	DurationMicros       *int64       `json:"durationMicros"`
	ElapsedTime          *float64     `json:"elapsedTime"`
	ElapsedTimeMicros    *int64       `json:"elapsedTimeMicros"`
	ElapsedTimeNow       *float64     `json:"elapsedTimeNow"`
	ElapsedTimeNowMicros *int64       `json:"elapsedTimeNowMicros"`
	Timestamp            string       `json:"timestamp"`
	TimestampEpochMicros *json.Number `json:"timestampEpochMicros"`
	PlaybackRate         *float64     `json:"playbackRate"`
	ArtworkData          string       `json:"artworkData"`
	ArtworkMimeType      string       `json:"artworkMimeType"`
}

// ParseMediaControlLine parses one JSON line from `media-control stream`.
// It handles both wrapped `{type,diff,payload}` events (merging incremental diffs into accum)
// and flat payload objects.
func ParseMediaControlLine(line []byte, accum *mediaControlAccum, now time.Time) (AudioMediaState, bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	if accum == nil {
		m := make(mediaControlAccum)
		accum = &m
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(line, &rawMap); err != nil {
		return AudioMediaState{}, false, err
	}

	if _, hasPayload := rawMap["payload"]; hasPayload {
		var env mediaControlEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return AudioMediaState{}, false, err
		}
		if env.Type != "" && env.Type != "data" {
			return AudioMediaState{}, false, nil
		}
		if env.Payload == nil {
			*accum = make(mediaControlAccum)
			return StoppedState(now), true, nil
		}
		if !env.Diff {
			*accum = make(mediaControlAccum, len(env.Payload))
		} else {
			invalidateStaleDiffFields(*accum, env.Payload, now)
		}
		for k, v := range env.Payload {
			if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				delete(*accum, k)
			} else {
				(*accum)[k] = v
			}
		}
	} else {
		*accum = rawMap
	}

	if len(*accum) == 0 {
		return StoppedState(now), true, nil
	}

	mergedBytes, err := json.Marshal(*accum)
	if err != nil {
		return AudioMediaState{}, false, err
	}
	var p mediaControlPayload
	if err := json.Unmarshal(mergedBytes, &p); err != nil {
		return AudioMediaState{}, false, err
	}

	playbackState := PlaybackStopped
	active := false
	if p.Playing != nil {
		active = true
		if *p.Playing {
			playbackState = PlaybackPlaying
		} else {
			playbackState = PlaybackPaused
		}
	} else if st := strings.ToLower(strings.TrimSpace(firstNonEmpty(p.PlaybackState, p.State))); st != "" {
		switch st {
		case PlaybackPlaying:
			active = true
			playbackState = PlaybackPlaying
		case PlaybackPaused:
			active = true
			playbackState = PlaybackPaused
		case PlaybackStopped:
			active = false
			playbackState = PlaybackStopped
		}
	} else if strings.TrimSpace(p.Title) != "" || strings.TrimSpace(p.BundleIdentifier) != "" {
		active = true
		playbackState = PlaybackPaused
	}

	if !active || (strings.TrimSpace(p.Title) == "" && strings.TrimSpace(p.Artist) == "" && strings.TrimSpace(p.BundleIdentifier) == "" && p.Playing == nil) {
		return StoppedState(now), true, nil
	}

	var durationMs int64
	if p.DurationMicros != nil && *p.DurationMicros > 0 {
		durationMs = *p.DurationMicros / 1000
	} else if p.Duration != nil && *p.Duration > 0 {
		durationMs = int64(math.Round(*p.Duration * 1000))
	}

	rate := 0.0
	if p.PlaybackRate != nil {
		rate = *p.PlaybackRate
	} else if playbackState == PlaybackPlaying {
		rate = 1.0
	}
	if playbackState == PlaybackPlaying && rate <= 0 {
		rate = 1.0
	} else if playbackState != PlaybackPlaying {
		rate = 0.0
	}

	var positionMs int64
	var hasBasePos bool
	if p.ElapsedTimeMicros != nil && *p.ElapsedTimeMicros >= 0 {
		positionMs = *p.ElapsedTimeMicros / 1000
		hasBasePos = true
	} else if p.ElapsedTime != nil && *p.ElapsedTime >= 0 {
		positionMs = int64(math.Round(*p.ElapsedTime * 1000))
		hasBasePos = true
	}

	if hasBasePos {
		if anchorTime, ok := parseMediaControlTimestamp(p.TimestampEpochMicros, p.Timestamp, now); ok {
			if playbackState == PlaybackPlaying && now.After(anchorTime) {
				elapsedMs := float64(now.Sub(anchorTime).Milliseconds()) * rate
				positionMs += int64(math.Round(elapsedMs))
			}
		}
	} else if p.ElapsedTimeNowMicros != nil && *p.ElapsedTimeNowMicros >= 0 {
		positionMs = *p.ElapsedTimeNowMicros / 1000
	} else if p.ElapsedTimeNow != nil && *p.ElapsedTimeNow >= 0 {
		positionMs = int64(math.Round(*p.ElapsedTimeNow * 1000))
	} else if anchorTime, ok := parseMediaControlTimestamp(p.TimestampEpochMicros, p.Timestamp, now); ok {
		if playbackState == PlaybackPlaying && now.After(anchorTime) {
			elapsedMs := float64(now.Sub(anchorTime).Milliseconds()) * rate
			positionMs = int64(math.Round(elapsedMs))
		}
	}

	if durationMs > 0 && positionMs > durationMs {
		positionMs = durationMs
	}
	if positionMs < 0 {
		positionMs = 0
	}

	appName := strings.TrimSpace(p.Application)
	if appName == "" {
		appName = FriendlyAppName(p.BundleIdentifier)
	}

	return AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: playbackState,
		Title:         strings.TrimSpace(p.Title),
		Artist:        strings.TrimSpace(p.Artist),
		Album:         strings.TrimSpace(p.Album),
		App:           appName,
		DurationMs:    durationMs,
		PositionMs:    positionMs,
		PlaybackRate:    rate,
		TimestampMs:     now.UnixMilli(),
		ArtworkMimeType: strings.TrimSpace(p.ArtworkMimeType),
		ArtworkData:     strings.TrimSpace(p.ArtworkData),
	}, true, nil
}

// FriendlyAppName maps common macOS bundle identifiers to concise display names.
func FriendlyAppName(bundleID string) string {
	id := strings.TrimSpace(bundleID)
	switch id {
	case "":
		return ""
	case "com.apple.Music":
		return "Music"
	case "com.spotify.client":
		return "Spotify"
	case "com.google.Chrome":
		return "Chrome"
	case "com.apple.Safari":
		return "Safari"
	case "org.mozilla.firefox":
		return "Firefox"
	case "com.brave.Browser":
		return "Brave"
	case "com.microsoft.edgemac":
		return "Edge"
	case "com.colliderli.iina":
		return "IINA"
	case "org.videolan.vlc":
		return "VLC"
	case "com.netease.163music":
		return "NetEaseMusic"
	case "com.tencent.QQMusicMac":
		return "QQMusic"
	case "com.apple.QuickTimePlayerX":
		return "QuickTime Player"
	default:
		if idx := strings.LastIndex(id, "."); idx >= 0 && idx+1 < len(id) {
			return id[idx+1:]
		}
		return id
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func invalidateStaleDiffFields(accum mediaControlAccum, payload map[string]json.RawMessage, now time.Time) {
	hasKey := func(k string) bool {
		_, ok := payload[k]
		return ok
	}
	fieldChanged := func(k string) bool {
		next, ok := payload[k]
		if !ok {
			return false
		}
		prev, existed := accum[k]
		if !existed {
			return !bytes.Equal(bytes.TrimSpace(next), []byte("null"))
		}
		return !bytes.Equal(bytes.TrimSpace(prev), bytes.TrimSpace(next))
	}
	nonZeroJSON := func(raw json.RawMessage) bool {
		s := strings.TrimSpace(string(raw))
		return s != "" && s != "null" && s != "0" && s != "0.0"
	}

	if hasKey("elapsedTime") && !hasKey("elapsedTimeMicros") {
		delete(accum, "elapsedTimeMicros")
	}
	if hasKey("elapsedTimeMicros") && !hasKey("elapsedTime") {
		delete(accum, "elapsedTime")
	}
	if hasKey("duration") && !hasKey("durationMicros") {
		delete(accum, "durationMicros")
	}
	if hasKey("durationMicros") && !hasKey("duration") {
		delete(accum, "duration")
	}
	if hasKey("timestamp") && !hasKey("timestampEpochMicros") {
		delete(accum, "timestampEpochMicros")
	}
	if hasKey("timestampEpochMicros") && !hasKey("timestamp") {
		delete(accum, "timestamp")
	}

	// NetEaseMusic regenerates contentItemIdentifier even on pause/resume.
	// Only use it as a fallback when there is no track title to identify.
	title := strings.TrimSpace(string(accum["title"]))
	trackChanged := fieldChanged("title") || fieldChanged("bundleIdentifier") ||
		((title == "" || title == "null" || title == `""`) && fieldChanged("contentItemIdentifier")) ||
		fieldChanged("uniqueIdentifier") ||
		(fieldChanged("duration") && nonZeroJSON(accum["duration"])) ||
		(fieldChanged("durationMicros") && nonZeroJSON(accum["durationMicros"]))

	hasElapsed := hasKey("elapsedTime") || hasKey("elapsedTimeMicros") ||
		hasKey("elapsedTimeNow") || hasKey("elapsedTimeNowMicros")
	if trackChanged && !hasElapsed {
		delete(accum, "elapsedTime")
		delete(accum, "elapsedTimeMicros")
		delete(accum, "elapsedTimeNow")
		delete(accum, "elapsedTimeNowMicros")
	}

	hasTimestamp := hasKey("timestamp") || hasKey("timestampEpochMicros")
	if !hasTimestamp && (trackChanged || hasElapsed ||
		hasKey("playing") || hasKey("playbackState") || hasKey("state") ||
		hasKey("playbackRate")) {
		delete(accum, "timestamp")
		delete(accum, "timestampEpochMicros")
		// Anchor a partial resume locally until the player's timestamp arrives.
		// Otherwise an artwork-only diff can rewind to the pause position.
		if bytes.Equal(payload["playing"], []byte("true")) {
			accum["timestampEpochMicros"] = json.RawMessage(strconv.FormatInt(now.UnixMicro(), 10))
		}
	}
}

func parseMediaControlTimestamp(epochMicros *json.Number, rawTS string, now time.Time) (time.Time, bool) {
	var ts time.Time
	if epochMicros != nil {
		if micros, err := epochMicros.Int64(); err == nil && micros > 0 {
			ts = time.UnixMicro(micros)
		} else if f, err := epochMicros.Float64(); err == nil && f > 0 {
			ts = time.UnixMicro(int64(math.Round(f)))
		}
	} else if s := strings.TrimSpace(rawTS); s != "" {
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05-0700"} {
			if parsed, err := time.Parse(layout, s); err == nil {
				ts = parsed
				break
			}
		}
	}
	if ts.IsZero() || ts.Unix() <= 1_000_000_000 {
		return time.Time{}, false
	}
	if !now.IsZero() && now.Sub(ts) > 24*time.Hour {
		return time.Time{}, false
	}
	return ts, true
}
