//! UDP associations over the shared turntf realtime connection.

use anyhow::{ensure, Context, Result};
use prost::Message;
use proto::TunnelEnvelope;

mod relay;
pub use relay::UdpRelay;

pub mod proto {
    include!(concat!(env!("OUT_DIR"), "/turntf.portforward.v1.rs"));
}

pub const PACKET_MAGIC: [u8; 5] = *b"\0TPF\x01";
pub const PROTOCOL_VERSION: &str = "tunnel-v1alpha1";

fn validate(env: &TunnelEnvelope) -> Result<()> {
    ensure!(
        env.protocol_version == PROTOCOL_VERSION,
        "unsupported tunnel protocol version"
    );
    ensure!(env.body.is_some(), "missing tunnel body");
    Ok(())
}

pub fn encode_packet_frame(mut env: TunnelEnvelope) -> Result<Vec<u8>> {
    validate(&env)?;
    let mut frame = Vec::with_capacity(PACKET_MAGIC.len() + env.encoded_len());
    frame.extend_from_slice(&PACKET_MAGIC);
    // Match Go's exact encoding: regular fields (including tag 8), then the oneof.
    let body = env.body.take().expect("validated body");
    env.encode(&mut frame)?;
    body.encode(&mut frame);
    Ok(frame)
}

pub fn decode_packet_frame(frame: &[u8]) -> Result<TunnelEnvelope> {
    let bytes = frame
        .strip_prefix(&PACKET_MAGIC)
        .context("not a port-forward frame")?;
    let env = TunnelEnvelope::decode(bytes).context("decode tunnel frame")?;
    validate(&env)?;
    Ok(env)
}
