# turntf-speaker

Stream system audio from Linux, Windows or macOS to a paired phone. The Rust
daemon sends stereo Opus over RTP, switches between LAN, [optional ICE/QUIC
P2P](docs/rust.md#peer-to-peer-audio) and a turntf relay without restarting
capture, and synchronizes playback controls,
track details and cover art. Use the CLI or the Tauri v2 tray app.

## Quick start

Install the [platform prerequisites](docs/rust.md#prerequisites) first. The CLI
and tray app share [pc.yaml](configs/pc.example.yaml). Run `init-config` only
when setting up a new configuration.

```sh
cargo build --locked -p speaker-daemon
target/debug/turntf-speaker init-config
# Set turntf.base_url, turntf.credentials and peer.server_user in pc.yaml.
target/debug/turntf-speaker test-connection --json
target/debug/turntf-speaker toggle
target/debug/turntf-speaker status
target/debug/turntf-speaker stop
```

## Desktop

The tray app includes the daemon. You can also configure the connection in
Settings and start streaming from the tray.

```sh
npm ci --prefix ui-web
npm run build --prefix ui-web
cargo run --locked --manifest-path apps/speaker-desktop/Cargo.toml --features custom-protocol
```

## Development

The [Rust workspace](crates/) contains the daemon, audio and media backends,
configuration, routing, wire protocols and [turntf SDK adapter](crates/turntf/README.md).
The [Tauri app](apps/speaker-desktop/) and [Vue frontend](ui-web/) build separately.

Run `cargo test --locked --workspace` for the core suite. See the
[build and verification guide](docs/rust.md) for desktop tests, isolated audio
capture, relay interoperability and local IPC commands.
