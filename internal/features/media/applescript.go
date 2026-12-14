package media

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// AppleScriptRunner executes an AppleScript snippet and returns stdout.
type AppleScriptRunner interface {
	Run(ctx context.Context, script string) (string, error)
}

type OsaScriptRunner struct{}

func (OsaScriptRunner) Run(ctx context.Context, script string) (string, error) {
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return "", fmt.Errorf("osascript: %w (%s)", err, msg)
		}
		return "", fmt.Errorf("osascript: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// AppleScriptBackend queries and controls Music.app and Spotify.app via osascript,
// checking process state first so missing/closed players are never compiled or launched.
type AppleScriptBackend struct {
	Runner         AppleScriptRunner
	RunningPlayers func(ctx context.Context) []string
}

func (a *AppleScriptBackend) runner() AppleScriptRunner {
	if a.Runner != nil {
		return a.Runner
	}
	return OsaScriptRunner{}
}

func (a *AppleScriptBackend) runningPlayers(ctx context.Context) []string {
	if a.RunningPlayers != nil {
		return a.RunningPlayers(ctx)
	}
	var out []string
	for _, name := range []string{"Music", "Spotify"} {
		if err := exec.CommandContext(ctx, "pgrep", "-x", name).Run(); err == nil {
			out = append(out, name)
		}
	}
	return out
}

func playerQueryScript(appName string) string {
	return fmt.Sprintf(`
set sep to (ASCII character 30)
tell application %q
	set pState to (player state as string)
	if pState is "playing" or pState is "paused" then
		set trkName to ""
		set trkArtist to ""
		set trkAlbum to ""
		set trkDur to 0
		set trkPos to 0
		try
			set trkName to (name of current track as string)
			set trkArtist to (artist of current track as string)
			set trkAlbum to (album of current track as string)
			set trkDur to (duration of current track)
			set trkPos to player position
		end try
		return %q & sep & pState & sep & trkName & sep & trkArtist & sep & trkAlbum & sep & (trkDur as string) & sep & (trkPos as string)
	end if
end tell
return "NONE"
`, appName, appName)
}

func (a *AppleScriptBackend) Query(ctx context.Context) (AudioMediaState, error) {
	players := a.runningPlayers(ctx)
	if len(players) == 0 {
		return StoppedState(time.Now()), nil
	}

	var fallback *AudioMediaState
	var lastErr error
	for _, appName := range players {
		out, err := a.runner().Run(ctx, playerQueryScript(appName))
		if err != nil {
			lastErr = err
			continue
		}
		st, err := ParseAppleScriptOutput(out, time.Now())
		if err != nil {
			lastErr = err
			continue
		}
		if st.Active && st.PlaybackState == PlaybackPlaying {
			return st, nil
		}
		if st.Active && fallback == nil {
			cp := st
			fallback = &cp
		}
	}
	if fallback != nil {
		return *fallback, nil
	}
	if lastErr != nil {
		return AudioMediaState{}, lastErr
	}
	return StoppedState(time.Now()), nil
}

// ParseAppleScriptOutput converts the ASCII-30 delimited output from playerQueryScript into AudioMediaState.
func ParseAppleScriptOutput(out string, now time.Time) (AudioMediaState, error) {
	if now.IsZero() {
		now = time.Now()
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || trimmed == "NONE" {
		return StoppedState(now), nil
	}
	parts := strings.Split(trimmed, "\x1e")
	if len(parts) < 7 {
		return AudioMediaState{}, fmt.Errorf("unexpected osascript output field count %d", len(parts))
	}

	appName := strings.TrimSpace(parts[0])
	rawState := strings.ToLower(strings.TrimSpace(parts[1]))
	playbackState := PlaybackPaused
	rate := 0.0
	switch rawState {
	case "playing":
		playbackState = PlaybackPlaying
		rate = 1.0
	case "paused":
		playbackState = PlaybackPaused
	default:
		return StoppedState(now), nil
	}

	durVal, _ := strconv.ParseFloat(strings.TrimSpace(parts[5]), 64)
	posVal, _ := strconv.ParseFloat(strings.TrimSpace(parts[6]), 64)

	var durationMs int64
	if strings.EqualFold(appName, "Spotify") {
		// Spotify's AppleScript track duration is reported in milliseconds.
		durationMs = int64(durVal)
	} else {
		durationMs = int64(durVal * 1000)
	}
	if durationMs < 0 {
		durationMs = 0
	}
	positionMs := int64(posVal * 1000)
	if positionMs < 0 {
		positionMs = 0
	}

	return AudioMediaState{
		Type:          MsgTypeMediaState,
		Active:        true,
		PlaybackState: playbackState,
		Title:         strings.TrimSpace(parts[2]),
		Artist:        strings.TrimSpace(parts[3]),
		Album:         strings.TrimSpace(parts[4]),
		App:           appName,
		DurationMs:    durationMs,
		PositionMs:    positionMs,
		PlaybackRate:  rate,
		TimestampMs:   now.UnixMilli(),
	}, nil
}

// Execute attempts to control a running Music or Spotify instance via AppleScript.
// If neither player is running, it returns (false, nil) so the caller can fall back to HID keys.
func (a *AppleScriptBackend) Execute(ctx context.Context, cmd AudioMediaCommand) (bool, error) {
	players := a.runningPlayers(ctx)
	if len(players) == 0 {
		return false, nil
	}

	target := players[0]
	for _, appName := range players {
		if st, err := a.runner().Run(ctx, fmt.Sprintf("tell application %q to return (player state as string)", appName)); err == nil {
			if strings.EqualFold(strings.TrimSpace(st), "playing") {
				target = appName
				break
			}
		}
	}

	var verb string
	switch cmd.Command {
	case CmdPlay:
		verb = "play"
	case CmdPause:
		verb = "pause"
	case CmdPlayPause:
		verb = "playpause"
	case CmdNext:
		verb = "next track"
	case CmdPrevious:
		verb = "previous track"
	case CmdStop:
		if target == "Music" {
			verb = "stop"
		} else {
			verb = "pause"
		}
	case CmdSeek:
		secs := float64(cmd.PositionMs) / 1000.0
		verb = fmt.Sprintf("set player position to %.3f", secs)
	default:
		return false, fmt.Errorf("unsupported command %q", cmd.Command)
	}

	script := fmt.Sprintf("tell application %q to %s", target, verb)
	if _, err := a.runner().Run(ctx, script); err != nil {
		return true, err
	}
	return true, nil
}
