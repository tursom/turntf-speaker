# turntf-speaker

## Rust desktop and CLI

The cross-platform Rust implementation lives in `crates/`, `apps/speaker-desktop/`
and `ui-web/`. See [Rust setup and verification](docs/rust.md) for Linux,
Windows and macOS. The Go and Swift implementation below remains available for
macOS and protocol regression testing. Run only one daemon per state directory.

## Original macOS implementation

macOS system audio capture (`BlackHole 2ch` + low-latency CoreAudio `AUHAL` / `libopus` RTP, with `ffmpeg` fallback) and adaptive `DIRECT` LAN / `turntf` `/ws/realtime` relay client, paired with a native macOS menu bar control UI (`TurntfSpeaker.app`) and an extensible modular daemon architecture.

## Architecture Overview

- `internal/control` — Shared `turntf` `/ws/realtime` (`RealtimeStream: true, TransientOnly: true`) `SignalingBus` + `tunnel-v1alpha1` `UDPRelay` client (single WebSocket connection multiplexing JSON control signaling and binary `TPF` relay frames).
- `internal/routing` — `TA-PING` / `TA-PONG` LAN UDP prober + `RELAY <-> DIRECT` hysteresis state machine with lock-free atomic route switching (never restarts `ffmpeg`).
- `internal/features/audio` — `SwitchAudioSource` output switching + guaranteed restoration (including crash state recovery and built-in speaker fallback), native CoreAudio `AUHAL` + `libopus` low-latency Opus RTP pipeline (with low-latency `ffmpeg` fallback), and `audio_lan_discover` / `audio_lan_info` signaling.
- `internal/features/media` — Now Playing sync (`audio_media_state`) & remote playback control (`audio_media_command` with `peer.server_user` allowlist) via `media-control` CLI with automatic AppleScript (`Music` / `Spotify`) + CGO HID media-key fallback.
- `internal/app` — Extensible `Module` lifecycle manager, ordered cleanup on exit/signal, bounded log ring, and Unix domain socket HTTP+JSON IPC (`/v1/status`, `/v1/modules/{id}/enable|disable|action`, `/v1/shutdown`).
- `ui/macos` — Native SwiftUI/AppKit macOS menu bar app (`TurntfSpeaker.app`) rendering dynamic module cards, route telemetry, LAN probe RTTs, live logs, and one-click Start/Stop.

## Prerequisites

`ffmpeg` and `switchaudio-osx` (`SwitchAudioSource`) are standard Homebrew formulae; `ungive/media-control` (`media-control`) provides system-wide Now Playing & media control; `blackhole-2ch` is a kernel/HAL driver `.pkg` cask requiring admin password and reboot:

```bash
./scripts/install-deps.sh
```

> First-time audio capture on macOS triggers the **Microphone permission** prompt for `ffmpeg` / `TurntfSpeaker`. Allow access so `avfoundation` can read from `BlackHole 2ch`. While `BlackHole 2ch` is active, Mac volume keys are disabled; adjust volume on your phone.

## Quick Start

1. Create starter config (`~/.config/turntf-speaker/pc.yaml`):
   ```bash
   ./bin/turntf-speaker-darwin-arm64 init-config
   # edit ~/.config/turntf-speaker/pc.yaml with your turntf credentials & peer user_id
   ```
2. Check environment:
   ```bash
   ./bin/turntf-speaker-darwin-arm64 doctor
   ```
3. Launch the Menu Bar UI:
   ```bash
   open ./bin/TurntfSpeaker.app
   ```
   Or control from CLI / macOS Shortcuts:
   ```bash
   ./bin/turntf-speaker-darwin-arm64 run -c ~/.config/turntf-speaker/pc.yaml
   ./bin/turntf-speaker-darwin-arm64 toggle -c ~/.config/turntf-speaker/pc.yaml
   ./bin/turntf-speaker-darwin-arm64 status
   ```

## Build & Test

```bash
go test -race ./...
./scripts/build-all.sh
```

## Extending with New Features

1. Implement `app.Module` in `internal/features/<your_feature>`.
2. Subscribe to custom JSON message types via `bus.RegisterJSON("<type>", ...)` if needed.
3. Register the module in `cmd/turntf-speaker/main.go` via `daemon.Register(...)`.
4. Expose `Actions` (`button` / `choice`) in `ModuleSnapshot` — `TurntfSpeaker.app` renders new module cards and controls automatically.
