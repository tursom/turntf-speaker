package media

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	MsgTypeMediaState   = "audio_media_state"
	MsgTypeMediaCommand = "audio_media_command"

	PlaybackPlaying = "playing"
	PlaybackPaused  = "paused"
	PlaybackStopped = "stopped"

	CmdPlay      = "play"
	CmdPause     = "pause"
	CmdPlayPause = "play_pause"
	CmdNext      = "next"
	CmdPrevious  = "previous"
	CmdStop      = "stop"
	CmdSeek      = "seek"
	CmdSync      = "sync"

	PositionJumpThresholdMs int64 = 2000
)

// AudioMediaState represents the PC -> phone `audio_media_state` signaling payload.
type AudioMediaState struct {
	Type          string  `json:"type"`
	Active        bool    `json:"active"`
	PlaybackState string  `json:"playback_state"`
	Title         string  `json:"title"`
	Artist        string  `json:"artist"`
	Album         string  `json:"album"`
	App           string  `json:"app"`
	DurationMs    int64   `json:"duration_ms"`
	PositionMs    int64   `json:"position_ms"`
	PlaybackRate    float64 `json:"playback_rate"`
	TimestampMs     int64   `json:"timestamp_ms"`
	ArtworkHash     string  `json:"artwork_hash"`
	ArtworkMimeType string  `json:"artwork_mime_type,omitempty"`
	ArtworkData     string  `json:"artwork_data,omitempty"`
}

func StoppedState(now time.Time) AudioMediaState {
	if now.IsZero() {
		now = time.Now()
	}
	return AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        false,
		PlaybackState: PlaybackStopped,
		TimestampMs:   now.UnixMilli(),
	}
}

// AudioMediaCommand represents the phone -> PC `audio_media_command` signaling payload.
type AudioMediaCommand struct {
	Type        string `json:"type"`
	RequestID   string `json:"request_id"`
	Command     string `json:"command"`
	PositionMs  int64  `json:"position_ms"`
	TimestampMs int64  `json:"timestamp_ms"`
}

// ParseMediaCommand decodes and validates an incoming `audio_media_command` packet.
func ParseMediaCommand(raw []byte) (AudioMediaCommand, error) {
	var cmd AudioMediaCommand
	if err := json.Unmarshal(raw, &cmd); err != nil {
		return AudioMediaCommand{}, fmt.Errorf("decode audio_media_command: %w", err)
	}
	if cmd.Type != MsgTypeMediaCommand {
		return AudioMediaCommand{}, fmt.Errorf("unexpected message type %q", cmd.Type)
	}
	cmd.Command = strings.ToLower(strings.TrimSpace(cmd.Command))
	switch cmd.Command {
	case CmdPlay, CmdPause, CmdPlayPause, CmdNext, CmdPrevious, CmdStop, CmdSync:
	case CmdSeek:
		if cmd.PositionMs < 0 {
			return AudioMediaCommand{}, fmt.Errorf("invalid seek position_ms %d", cmd.PositionMs)
		}
	case "":
		return AudioMediaCommand{}, errors.New("missing command")
	default:
		return AudioMediaCommand{}, fmt.Errorf("unsupported media command %q", cmd.Command)
	}
	return cmd, nil
}

// ShouldPublishState applies spec deduplication & throttling:
// publish only when active/playback_state/metadata/duration/rate changes,
// or when measured position_ms deviates > 2000ms from the extrapolated position.
func ShouldPublishState(prev AudioMediaState, hasPrev bool, next AudioMediaState, lastSentAt, now time.Time) bool {
	if !hasPrev {
		return true
	}
	if prev.Active != next.Active ||
		prev.PlaybackState != next.PlaybackState ||
		prev.Title != next.Title ||
		prev.Artist != next.Artist ||
		prev.Album != next.Album ||
		prev.App != next.App ||
		prev.DurationMs != next.DurationMs ||
		prev.ArtworkHash != next.ArtworkHash ||
		math.Abs(prev.PlaybackRate-next.PlaybackRate) > 1e-6 {
		return true
	}
	if !next.Active || next.PlaybackState == PlaybackStopped {
		return false
	}

	if next.PositionMs+500 < prev.PositionMs {
		return true
	}

	expectedPos := prev.PositionMs
	if prev.PlaybackState == PlaybackPlaying && !lastSentAt.IsZero() && now.After(lastSentAt) {
		rate := prev.PlaybackRate
		if rate <= 0 {
			rate = 1.0
		}
		elapsedMs := float64(now.Sub(lastSentAt).Milliseconds()) * rate
		expectedPos += int64(math.Round(elapsedMs))
	}
	if next.PositionMs == 0 && expectedPos >= 800 {
		return true
	}
	delta := next.PositionMs - expectedPos
	if delta < 0 {
		delta = -delta
	}
	return delta > PositionJumpThresholdMs
}

// ExtrapolateState advances PositionMs to now when actively playing, anchored at TimestampMs.
func ExtrapolateState(st AudioMediaState, now time.Time) AudioMediaState {
	if now.IsZero() {
		now = time.Now()
	}
	if st.PositionMs < 0 {
		st.PositionMs = 0
	}
	if !st.Active || st.PlaybackState != PlaybackPlaying {
		if st.DurationMs > 0 && st.PositionMs > st.DurationMs {
			st.PositionMs = st.DurationMs
		}
		return st
	}
	nowMs := now.UnixMilli()
	if st.TimestampMs > 0 && nowMs > st.TimestampMs {
		rate := st.PlaybackRate
		if rate <= 0 {
			rate = 1.0
		}
		elapsedMs := float64(nowMs-st.TimestampMs) * rate
		st.PositionMs += int64(math.Round(elapsedMs))
		st.TimestampMs = nowMs
	}
	if st.DurationMs > 0 && st.PositionMs > st.DurationMs {
		st.PositionMs = st.DurationMs
	}
	return st
}
