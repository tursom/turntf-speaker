use super::{active, artwork, MediaCommand, MediaProvider, MediaState};
use anyhow::{bail, ensure, Context, Result};
use async_trait::async_trait;
use futures_util::StreamExt;
use speaker_protocol::now_ms;
use std::{
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    process::Stdio,
    time::Duration,
};
use tokio::{
    process::Command,
    sync::watch,
    time::{sleep, timeout},
};
use tokio_util::codec::{FramedRead, LinesCodec};

mod applescript;
mod stream;

fn resolve(path: &str) -> Option<PathBuf> {
    let path = path.trim();
    let binary = if path.is_empty() {
        "media-control"
    } else {
        path
    };
    let env = std::env::var_os("PATH").unwrap_or_default();
    std::env::split_paths(&env)
        .chain([
            PathBuf::from("/opt/homebrew/bin"),
            PathBuf::from("/usr/local/bin"),
        ])
        .map(|dir| dir.join(binary))
        .find(|path| {
            path.metadata()
                .is_ok_and(|m| m.is_file() && m.permissions().mode() & 0o111 != 0)
        })
}

pub(super) fn open(backend: &str, path: &str) -> Result<Box<dyn MediaProvider>> {
    if backend != "applescript" {
        if let Some(binary) = resolve(path) {
            let (sender, updates) = watch::channel(None);
            let executable = binary.clone();
            tokio::spawn(async move {
                loop {
                    tokio::select! {
                        _ = sender.closed() => return,
                        _ = listen(&executable, &sender) => { sender.send_replace(None); }
                    }
                    sleep(Duration::from_secs(2)).await;
                }
            });
            return Ok(Box::new(Control {
                binary,
                updates,
                fallback: (backend != "media-control").then(applescript::AppleScript::default),
            }));
        }
        ensure!(
            backend != "media-control",
            "media-control executable not found"
        );
    }
    Ok(Box::new(applescript::AppleScript::default()))
}

async fn listen(binary: &Path, sender: &watch::Sender<Option<MediaState>>) -> Result<()> {
    let mut child = Command::new(binary)
        .args(["stream", "--micros"])
        .kill_on_drop(true)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()?;
    let stdout = child
        .stdout
        .take()
        .context("missing media-control stdout")?;
    let mut lines = FramedRead::new(stdout, LinesCodec::new_with_max_length(16 * 1024 * 1024));
    let mut parser = stream::Accumulator::default();
    while let Some(line) = lines.next().await {
        let line = line?;
        // Image decoding and potentially multi-MiB JSON parsing do not belong on the runtime.
        let now = now_ms();
        let (next, state) = tokio::task::spawn_blocking(move || {
            let state = parser.update(&line, now);
            (parser, state)
        })
        .await?;
        parser = next;
        if let Some(state) = state {
            sender.send(Some(state))?;
        }
    }
    Ok(())
}

struct Control {
    binary: PathBuf,
    updates: watch::Receiver<Option<MediaState>>,
    fallback: Option<applescript::AppleScript>,
}

async fn output(binary: &Path, args: &[&str]) -> Result<String> {
    let result = timeout(
        Duration::from_secs(5),
        Command::new(binary).args(args).kill_on_drop(true).output(),
    )
    .await??;
    ensure!(
        result.status.success(),
        "{}: {}",
        binary.display(),
        String::from_utf8_lossy(&result.stderr).trim()
    );
    Ok(String::from_utf8(result.stdout)?.trim().into())
}

#[async_trait]
impl MediaProvider for Control {
    fn backend(&self) -> &'static str {
        "media-control"
    }
    async fn changed(&mut self) {
        if self.updates.changed().await.is_err() {
            std::future::pending().await
        }
    }
    async fn state(&mut self) -> Result<MediaState> {
        let current = self.updates.borrow_and_update().clone();
        if let Some(mut state) = current {
            state.extrapolate(now_ms());
            state.timestamp_ms = now_ms();
            return Ok(state);
        }
        if let Some(apple) = &mut self.fallback {
            return apple.state().await;
        }
        Ok(MediaState::stopped())
    }
    async fn command(&mut self, cmd: &MediaCommand) -> Result<()> {
        let micros;
        let args: &[&str] = match cmd.command.as_str() {
            "play" => &["play"],
            "pause" => &["pause"],
            "play_pause" => &["toggle-play-pause"],
            "next" => &["next-track"],
            "previous" => &["previous-track"],
            "sync" => return Ok(()),
            "stop" => &["stop"],
            "seek" if cmd.position_ms >= 0 => {
                micros = cmd
                    .position_ms
                    .checked_mul(1000)
                    .context("position overflow")?
                    .to_string();
                &["seek", "--micros", &micros]
            }
            _ => bail!("unsupported media-control command"),
        };
        let mut result = output(&self.binary, args).await;
        if result.is_err() && cmd.command == "stop" {
            result = output(&self.binary, &["pause"]).await;
        }
        if result.is_err() {
            if let Some(apple) = &mut self.fallback {
                return apple.command(cmd).await;
            }
        }
        result.map(|_| ())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[tokio::test]
    async fn stream_wakes_and_seek_uses_microseconds() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("mock");
        std::fs::write(
            &path,
            r##"#!/bin/sh
if [ "$1" = stream ]; then
    printf '%s\n' '{"playing":true,"title":"Test","duration":120,"elapsedTime":1.25}'
    exec sleep 10
fi
test "$*" = 'seek --micros 1234000'
"##,
        )?;
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700))?;
        let mut control = open("media-control", path.to_str().unwrap())?;
        timeout(Duration::from_secs(3), control.changed()).await?;
        let state = control.state().await?;
        assert_eq!(state.title, "Test");
        assert!(state.position_ms >= 1250);
        control
            .command(&MediaCommand {
                command: "seek".into(),
                position_ms: 1234,
            })
            .await?;
        assert_eq!(open("applescript", "")?.backend(), "applescript");
        assert!(open("media-control", "/missing/executable").is_err());
        Ok(())
    }
}
