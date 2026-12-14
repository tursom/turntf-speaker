//! Realtime subset of turntf-rs. See README.md for provenance and protocol versions.
pub mod realtime;

#[allow(dead_code)]
mod proto {
    include!(concat!(env!("OUT_DIR"), "/notifier.client.v1.rs"));
}
