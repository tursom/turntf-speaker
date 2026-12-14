//! Speaker's supervised realtime client, backed by turntf-rs.
pub mod realtime;

#[cfg(test)]
#[allow(dead_code)]
mod proto {
    include!(concat!(env!("OUT_DIR"), "/notifier.client.v1.rs"));
}
