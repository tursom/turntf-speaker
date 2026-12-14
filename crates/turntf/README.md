# speaker-turntf

Speaker's realtime wrapper around the [turntf Rust SDK](https://github.com/tursom/turntf-rs/tree/233a63e2af28b5a60e95646b76e9488b7fb80938).
Sibling crates can keep `use turntf::realtime` with this dependency:

```toml
turntf = { package = "speaker-turntf", path = "../turntf" }
```

`start(Config)` returns a cloneable `Bus` and a single event receiver. Supply
either a login name or positive node and user IDs. The password is the exact
wire value, including for plain credentials; the wrapper does not hash or trim
it. Use HTTPS or WSS outside loopback tests.

The SDK handles `/ws/realtime` (`client-v1alpha5`, `transient_only`), heartbeat,
RPC correlation and ACK framing. SDK reconnect is disabled. The supervisor
rotates through distinct endpoints, limits login to the lesser of five seconds
and `request_timeout`, and backs off from 1 to 30 seconds between failed rounds.
`reconnect()` interrupts a dial, backoff or active session. `close()` waits for
shutdown. Each attempt owns a fresh SDK client and closes it even on cancellation.

## Delivery

`send` and `send_on` wait for server acceptance, not peer receipt. `send_on`
requires the current **local** session (`current_login().session` when logged
in); it does not select a remote session. `try_best_effort` checks the same
session, enqueues immediately and returns a `Receipt` to poll with `try_result`.
Each session has a 128-entry FIFO and up to 64 in-flight packet RPCs. Sends
start in order and can finish out of order. The deadline includes queue time.
Outstanding sends fail on disconnect and never move to the next session.

Drain events continuously. `Event::Packet` carries transient traffic. Durable
pushes, if received, produce `Event::Message` and are acknowledged only after
the event is queued and the cursor recorded. A full event queue or lagged SDK
subscription disconnects the session. `start_with_cursors` accepts a synchronous,
nonblocking `CursorStore`. The default keeps 4096 distinct `(recipient, node_id,
seq)` cursors for reconnect logins, without retaining message bodies. A zero
recipient represents a legacy cursor for the logged-in user.

## Verification

`proto/client.proto` is an exact copy from the pinned SDK for loopback mocks
only. The SDK requires login responses to include `user`, `protocol_version`
and a valid `session_ref`. Run from the `turntf-speaker` workspace root:

```sh
cargo test --locked -p speaker-turntf
cargo test --locked -p turntf-port-forward
TURNTF_BIN=/absolute/path/to/turntf cargo test --locked -p turntf-port-forward --test go_server -- --ignored
```
