# Rust speaker: build, run and verify

Use current stable Rust, CMake and a C/C++ toolchain. Desktop builds also need
Node.js 22.12+ and npm. The root workspace includes the [realtime SDK](../crates/turntf/README.md)
and the `turntf-port-forward` client; no sibling checkout or system protoc is required.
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
TURNTF_BIN=/absolute/path/to/turntf cargo test -p turntf-port-forward --test go_server -- --ignored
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
