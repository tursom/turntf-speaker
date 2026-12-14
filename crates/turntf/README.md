# turntf realtime SDK

`turntf::realtime` implements the speaker's transient-only `/ws/realtime`
client (`client-v1alpha5`). Pass the configured password unchanged, including
for `plain` credentials. Use HTTPS or WSS outside loopback tests. Both send
modes await a correlated `transient_accepted`, not a peer acknowledgement.
On disconnect, outstanding sends fail and are never replayed on a new session.
For ordered high-rate audio, `Bus::try_best_effort` also accepts a session
reference and returns a nonblocking receipt. The UDP relay checks these
receipts while transmitting and caps outstanding frames at 64. `current_login`
returns the active user and session. `start_with_cursors` accepts an alternative
`CursorStore`; storage callbacks run on the supervisor and must not block.

Drain the event receiver continuously. A full queue disconnects the session
instead of blocking RPC responses indefinitely. The last 4096 distinct pushed
message cursors are retained in memory across reconnects. Packets have no cursor.

## Provenance

Adapted from [tursom/turntf-rs](https://github.com/tursom/turntf-rs/tree/0bb35dc006bbac8967d86bc5fcb1efb855c09bc7)
(MIT): `build.rs`, client framing, URL conversion, login and packet mapping,
reference types and cursor handling. The speaker-specific supervisor owns a
bounded send queue per session and one event receiver across cluster failover.
`proto/client.proto` and `LICENSE` are unmodified from
[tursom/turntf-go v0.1.14](https://github.com/tursom/turntf-go/tree/v0.1.14),
including the stream envelope fields absent from the Rust reference. Only the
client schema is needed; tunnel framing belongs to `turntf-port-forward`.

## Verification

Run from the workspace root:

```sh
cmp crates/turntf/proto/client.proto "$(go env GOMODCACHE)/github.com/tursom/turntf-go@v0.1.14/proto/client.proto"
cargo test -p turntf
TURNTF_BIN=/absolute/path/to/turntf cargo test -p turntf-port-forward --test go_server -- --ignored
```

The opt-in test launches the Go binary on loopback with a temporary database
and a single-node cluster manager for transient routing. It logs in twice
(by name and by ID), sends JSON and binary packets, runs a UDP tunnel round trip with a simulated peer, and reconnects. Tested
with `tursom/turntf` at `8c37124`.
