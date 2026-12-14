# Rust speaker: build, run and verify

Use current stable Rust, CMake and a C/C++ toolchain. Desktop builds also need
Node.js 22.12+ and npm. Cargo fetches `turntf` and `turntf-p2p` from the pinned
[turntf-rs revision](https://github.com/tursom/turntf-rs/tree/233a63e2af28b5a60e95646b76e9488b7fb80938).
The workspace contains the [SDK adapter](../crates/turntf/README.md) and
`turntf-port-forward` client; no sibling checkout or system protoc is required.
The Tauri v2 app uses a separate lockfile so headless builds don't need WebKit.

## Prerequisites

- Linux: `./scripts/install-deps-linux.sh` on Debian/Ubuntu, Fedora or Arch.
  Use a logged-in desktop session with D-Bus and PulseAudio or PipeWire-Pulse.
  Both `pulse` and `pipewire` use the Pulse protocol. `pactl` manages the
  virtual sink and moves active streams. `auto` tries native capture first.
- Windows: install MSVC C++ Build Tools and WebView2. Use the tray prompt or
  `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/install-deps.ps1`
  to install VB-Cable with elevation. Without a driver, set `audio.switch_device: false`
  and `audio.device: default` for WASAPI loopback (local playback remains audible).
- macOS: run `./scripts/install-deps.sh`, allow microphone access to BlackHole
  and permit Automation for AppleScript when prompted. CoreAudio uses CPAL.
- When building bundled Opus with CMake 4, set `CMAKE_POLICY_VERSION_MINIMUM=3.5`.

## Start

```sh
cargo build --locked -p speaker-daemon
target/debug/turntf-speaker init-config
# Edit pc.yaml: set turntf.base_url, credentials and peer.server_user.
target/debug/turntf-speaker doctor
target/debug/turntf-speaker test-connection --json
target/debug/turntf-speaker toggle
target/debug/turntf-speaker status --json
target/debug/turntf-speaker module --mode force_relay action audio set_route_mode
target/debug/turntf-speaker module --mode auto action audio set_route_mode
target/debug/turntf-speaker stop
```

`run` runs in the foreground. Pass `-c PATH` or set `TURNTF_SPEAKER_CONFIG`
to override the config file. `config get` includes the password; do not share
its output. `config set` accepts the inner config object on stdin. Use HTTPS or
WSS: both password source options send the configured wire value unmodified.
Choose a login name **or** both numeric IDs. Only the configured peer may send
LAN information, tunnel packets or playback commands. Set `media.enabled: false`
on hosts without a desktop media service. Stop before changing IPC/state paths.

Default config: `$XDG_CONFIG_HOME/turntf-speaker/pc.yaml` on Linux (fallback
`~/.config/turntf-speaker/pc.yaml`), `~/.config/turntf-speaker/pc.yaml` on
macOS, `%APPDATA%\turntf-speaker\pc.yaml` on Windows. The daemon journals output
changes under the XDG state directory, `~/.local/state/turntf-speaker` or
`%LOCALAPPDATA%\turntf-speaker\state`. After a crash, restart with the same
state directory to restore the device, even if audio is now disabled.

The IPC endpoint is `turntf-speaker.sock` in that directory on Unix (0600) or
`\\.\pipe\turntf-speaker` on Windows. GET `/v1/status`, `/v1/status?logs=0`,
`/v1/logs`; POST `/v1/shutdown`, `/v1/modules/{id}/{enable,disable,action}`.
The action body is JSON, e.g. `{"action":"set_route_mode","params":{"mode":"auto"}}`.
The native pipeline hands RTP directly to the router. `local_rtp_port` and
`local_rtcp_port` remain config-compatible; `relay_udp_port` listens on IPv4 loopback.

## Peer-to-peer audio

The default remains LAN UDP or relay. To opt into ICE with mutually authenticated
QUIC, enable it in Settings or add this section to `pc.yaml` and restart:

```yaml
p2p:
  enabled: true
  stun: []
```

Use a dedicated `peer.server_user` with a compatible P2P responder. Only a
currently connected HTTPS/WSS endpoint can carry offers. The configured peer
can see your ICE candidate addresses. An empty list uses host candidates only;
for NAT traversal add up to four trusted UDP servers such as `stun:stun.example.com:3478`.
The servers will see your public address. No third-party server is preconfigured.

In `auto`, the priority is `DIRECT` (LAN UDP), `P2P`, then `RELAY`. While
negotiation is pending, or if the phone does not answer, RTP continues over
the relay. Failed negotiations retry after 30 seconds. Session and network
changes discard the old negotiation. Manual `force_relay` and `force_direct`
both bypass P2P. Packets larger than 1100 bytes fall back to the relay intact;
three consecutive oversized packets disable P2P until audio is restarted.
`status --json` reports `p2p_state`, `p2p_packets`, the current mode and RTT
in the audio module's `details.router` object. `requires_wss` means the active
signaling endpoint is not encrypted.

## Desktop

```sh
npm ci --prefix ui-web
npm run build --prefix ui-web
cargo run --locked --manifest-path apps/speaker-desktop/Cargo.toml --features custom-protocol
```

The tray executable also dispatches CLI commands and launches itself in `run`
mode. No standalone daemon binary or Vite server is required at runtime. Linux
tray hosts without click notifications use the tray menu. For a development
server and live reload, run `npx --yes --package @tauri-apps/cli@2 tauri dev`
from `apps/speaker-desktop`. The [CI workflow](../.github/workflows/rust.yml)
builds native packages and publishes installers for `v*` tags. Signing and
notarization require separate distribution credentials.

## Tests

```sh
cargo test --locked --workspace
cargo clippy --locked --workspace --all-targets -- -D warnings
cargo test --locked --manifest-path apps/speaker-desktop/Cargo.toml
# Optional, starts an isolated PulseAudio server; needs pulseaudio, pacat, pactl and ffmpeg.
./scripts/test-pulse.sh
# Optional, launches a local Go server with a temporary database.
TURNTF_BIN=/absolute/path/to/turntf cargo test --locked -p turntf-port-forward --test go_server -- --ignored
```

The Pulse test checks real native/FFmpeg tone capture, Opus decoding, LAN probe
and RTP forwarding, SIGKILL recovery and graceful restoration. The tunnel tests
check a local WebSocket peer and compare frames byte for byte against the five
[`testdata/*.hex` fixtures](../crates/turntf-port-forward/tests/testdata/).
Their original generator is preserved in [commit cdd91ab](https://github.com/tursom/turntf-speaker/blob/cdd91ab2c6944bbf2686d48e22da256592cfe3da/crates/turntf-port-forward/tests/testdata/generate.go).
No Go toolchain is needed for the Rust build or tests. For release
acceptance, use an actual phone to check relay playback, LAN transitions,
seeking and cover updates. On Windows verify both VB-Cable and driverless
loopback, including output restoration; on macOS check permissions and playback
with BlackHole and Music/Spotify.
