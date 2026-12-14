use super::{active, artwork, output, MediaCommand, MediaProvider, MediaState};
use anyhow::{bail, ensure, Context, Result};
use async_trait::async_trait;
use speaker_protocol::now_ms;
use std::path::Path;

#[derive(Default)]
pub(super) struct AppleScript {
    cache: artwork::urls::Cache,
    music_cover: Option<(String, artwork::Artwork)>,
}

async fn script(code: &str) -> Result<String> {
    output(Path::new("/usr/bin/osascript"), &["-e", code]).await
}

fn parse(app: &str, data: &str) -> Result<(MediaState, String)> {
    let fields: Vec<_> = data.split('\x1e').map(str::trim).collect();
    ensure!(fields.len() == 7, "invalid AppleScript response");
    let mut state = active(fields[0] == "playing", 1.0);
    state.app = app.into();
    state.title = fields[1].into();
    state.artist = fields[2].into();
    state.album = fields[3].into();
    let number = |s: &str| {
        s.replace(',', ".")
            .parse::<f64>()
            .unwrap_or_default()
            .max(0.)
    };
    state.duration_ms =
        (number(fields[4]) * if app == "Spotify" { 1. } else { 1000. }).round() as i64;
    state.position_ms = (number(fields[5]) * 1000.).round() as i64;
    Ok((state, fields[6].into()))
}

async fn select() -> Result<(&'static str, MediaState, String)> {
    let mut fallback = None;
    let mut error = None;
    for app in ["Music", "Spotify"] {
        // Avoid invoking the script compiler for uninstalled or closed applications.
        if output(Path::new("/usr/bin/pgrep"), &["-x", app])
            .await
            .is_err()
        {
            continue;
        }
        let artwork = if app == "Spotify" {
            "artwork url of current track"
        } else {
            "persistent ID of current track"
        };
        let query = format!(
            r#"
set sep to ASCII character 30
tell application "{app}"
    set st to player state as string
    if st is not "playing" and st is not "paused" then return "NONE"
    set art to ""
    try
        set art to {artwork} as string
    end try
    return st & sep & (name of current track as string) & sep & (artist of current track as string) & sep & (album of current track as string) & sep & (duration of current track as string) & sep & (player position as string) & sep & art
end tell"#
        );
        let item = script(&query).await.and_then(|raw| {
            if raw == "NONE" {
                Ok((MediaState::stopped(), String::new()))
            } else {
                parse(app, &raw)
            }
        });
        match item {
            Ok((s, art)) if s.playback_state == "playing" => return Ok((app, s, art)),
            Ok((s, art)) if fallback.is_none() || s.active => fallback = Some((app, s, art)),
            Err(e) => error = Some(e),
            _ => (),
        }
    }
    if let Some(item) = fallback {
        return Ok(item);
    }
    if let Some(e) = error {
        return Err(e);
    }
    Ok(("", MediaState::stopped(), String::new()))
}

async fn music_art() -> Result<artwork::Artwork> {
    // osascript's source form prints a data literal with a four-character type tag.
    let raw = output(
        Path::new("/usr/bin/osascript"),
        &[
            "-s",
            "s",
            "-e",
            "tell application \"Music\" to return raw data of artwork 1 of current track",
        ],
    )
    .await?;
    tokio::task::spawn_blocking(move || {
        let hex = raw
            .strip_prefix("\u{ab}data ")
            .and_then(|v| v.get(4..))
            .and_then(|v| v.strip_suffix('\u{bb}'))
            .context("missing artwork data")?;
        ensure!(
            hex.is_ascii() && hex.len() <= 2 * artwork::MAX_INPUT && hex.len() % 2 == 0,
            "invalid artwork"
        );
        let bytes: Vec<u8> = (0..hex.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&hex[i..i + 2], 16))
            .collect::<Result<_, _>>()?;
        artwork::process(&bytes)
    })
    .await?
}

#[async_trait]
impl MediaProvider for AppleScript {
    fn backend(&self) -> &'static str {
        "applescript"
    }
    async fn state(&mut self) -> Result<MediaState> {
        let (app, mut state, art) = select().await?;
        if app == "Spotify" {
            self.cache.attach(&art, &mut state).await;
        } else if app == "Music" && state.active {
            if art.is_empty() || !self.music_cover.as_ref().is_some_and(|(id, _)| *id == art) {
                self.music_cover = music_art().await.ok().map(|image| (art, image));
            }
            if let Some((_, image)) = &self.music_cover {
                image.attach(&mut state);
            }
        }
        state.extrapolate(now_ms());
        Ok(state)
    }
    async fn command(&mut self, cmd: &MediaCommand) -> Result<()> {
        if cmd.command == "sync" {
            return Ok(());
        }
        let (app, _, _) = select().await?;
        ensure!(!app.is_empty(), "no running Music or Spotify instance");
        let position;
        let action = match cmd.command.as_str() {
            "play" => "play",
            "pause" => "pause",
            "play_pause" => "playpause",
            "next" => "next track",
            "previous" => "previous track",
            "stop" if app == "Music" => "stop",
            "stop" => "pause",
            "seek" if cmd.position_ms >= 0 => {
                position = format!("set player position to ({} / 1000)", cmd.position_ms);
                &position
            }
            _ => bail!("unsupported AppleScript command"),
        };
        script(&format!("tell application \"{app}\" to {action}")).await?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn units() {
        for (app, duration) in [("Spotify", "180500"), ("Music", "180.5")] {
            let (s, _) = parse(
                app,
                &["paused", "Song", "Artist", "Album", duration, "42,5", ""].join("\x1e"),
            )
            .unwrap();
            assert_eq!((s.duration_ms, s.position_ms), (180500, 42500));
            assert_eq!(s.playback_rate, 0.);
        }
    }
}
