//! Platform media providers. The caller owns polling, peer validation and publication.
use anyhow::{bail, Result};
use async_trait::async_trait;
use speaker_config::MediaConfig;
use speaker_protocol::{MediaCommand, MediaState};

mod artwork;
#[cfg(any(target_os = "macos", all(test, target_os = "linux")))]
mod macos;
#[cfg(target_os = "linux")]
mod mpris;
#[cfg(windows)]
mod smtc;
#[cfg(any(windows, test))]
mod windows_time;

#[async_trait]
pub trait MediaProvider: Send {
    async fn state(&mut self) -> Result<MediaState>;
    async fn command(&mut self, cmd: &MediaCommand) -> Result<()>;
    /// Cancellation safe. Events may coalesce; read `state` for a fresh snapshot.
    async fn changed(&mut self) {
        std::future::pending().await
    }
    fn backend(&self) -> &'static str;
}

pub async fn open(cfg: &MediaConfig) -> Result<Box<dyn MediaProvider>> {
    match cfg.backend.trim().to_ascii_lowercase().as_str() {
        "none" => Ok(Box::new(Disabled)),
        #[cfg(target_os = "linux")]
        "" | "auto" | "mpris" => mpris::open().await,
        #[cfg(windows)]
        "" | "auto" | "smtc" => smtc::open().await,
        #[cfg(target_os = "macos")]
        backend @ ("" | "auto" | "media-control" | "applescript") => {
            macos::open(backend, &cfg.media_control_path)
        }
        backend => bail!(
            "unsupported media backend {backend:?} on {}",
            std::env::consts::OS
        ),
    }
}

struct Disabled;

#[async_trait]
impl MediaProvider for Disabled {
    async fn state(&mut self) -> Result<MediaState> {
        Ok(MediaState::stopped())
    }
    async fn command(&mut self, cmd: &MediaCommand) -> Result<()> {
        if cmd.command == "sync" {
            return Ok(());
        }
        bail!("media control disabled")
    }
    fn backend(&self) -> &'static str {
        "none"
    }
}

fn active(playing: bool, rate: f64) -> MediaState {
    MediaState {
        active: true,
        playback_state: if playing { "playing" } else { "paused" }.into(),
        playback_rate: if !playing {
            0.0
        } else if rate.is_finite() && rate > 0.0 {
            rate
        } else {
            1.0
        },
        ..MediaState::stopped()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn disabled_has_no_events() {
        let mut cfg = MediaConfig {
            backend: "none".into(),
            ..Default::default()
        };
        let mut provider = open(&cfg).await.unwrap();
        assert_eq!(provider.backend(), "none");
        assert!(!provider.state().await.unwrap().active);
        assert!(
            tokio::time::timeout(std::time::Duration::from_millis(10), provider.changed())
                .await
                .is_err()
        );
        cfg.backend = "invalid".into();
        assert!(open(&cfg).await.is_err());
    }
}
