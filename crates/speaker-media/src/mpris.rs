use super::{active, artwork::urls::Cache, MediaCommand, MediaProvider, MediaState};
use anyhow::{bail, ensure, Context, Result};
use async_trait::async_trait;
use futures_util::{stream, StreamExt};
use std::{collections::HashMap, time::Duration};
use tokio::sync::mpsc;
use zbus::{
    connection::Builder,
    message::Type,
    zvariant::{OwnedObjectPath, OwnedValue},
    Connection, MatchRule, MessageStream,
};

const ROOT: &str = "org.mpris.MediaPlayer2";
const PLAYER: &str = "org.mpris.MediaPlayer2.Player";
const PATH: &str = "/org/mpris/MediaPlayer2";
const PROPS: &str = "org.freedesktop.DBus.Properties";
type Props = HashMap<String, OwnedValue>;

#[cfg(test)]
mod tests;

pub async fn open() -> Result<Box<dyn MediaProvider>> {
    let bus = Builder::session()?
        .method_timeout(Duration::from_secs(2))
        .build()
        .await?;
    Ok(Box::new(Mpris::connect(bus).await?))
}

struct Mpris {
    bus: Connection,
    events: mpsc::Receiver<()>,
    current: String,
    cache: Cache,
}

struct Player {
    name: String,
    state: MediaState,
    track: Option<OwnedObjectPath>,
    art: String,
}

fn take<T: TryFrom<OwnedValue>>(props: &mut Props, key: &str) -> Option<T> {
    T::try_from(props.remove(key)?).ok()
}

fn parse(name: String, mut props: Props) -> Option<Player> {
    let status = take::<String>(&mut props, "PlaybackStatus")?;
    let mut meta = take::<Props>(&mut props, "Metadata").unwrap_or_default();
    let mut state = MediaState::stopped();
    if matches!(status.as_str(), "Playing" | "Paused") {
        state = active(
            status == "Playing",
            take(&mut props, "Rate").unwrap_or_default(),
        );
        state.app = name
            .trim_start_matches("org.mpris.MediaPlayer2.")
            .to_owned();
        state.position_ms = take::<i64>(&mut props, "Position")
            .unwrap_or_default()
            .max(0)
            / 1000;
        state.duration_ms = take::<i64>(&mut meta, "mpris:length")
            .unwrap_or_default()
            .max(0)
            / 1000;
        state.title = take(&mut meta, "xesam:title").unwrap_or_default();
        state.album = take(&mut meta, "xesam:album").unwrap_or_default();
        state.artist = take::<Vec<String>>(&mut meta, "xesam:artist")
            .unwrap_or_default()
            .join(", ");
    }
    Some(Player {
        name,
        state,
        track: take(&mut meta, "mpris:trackid"),
        art: take(&mut meta, "mpris:artUrl").unwrap_or_default(),
    })
}

impl Mpris {
    async fn connect(bus: Connection) -> Result<Self> {
        let mut streams = Vec::new();
        for rule in [
            MatchRule::builder()
                .msg_type(Type::Signal)
                .path(PATH)?
                .interface(PROPS)?
                .member("PropertiesChanged")?
                .build(),
            MatchRule::builder()
                .msg_type(Type::Signal)
                .path(PATH)?
                .interface(PLAYER)?
                .member("Seeked")?
                .build(),
            MatchRule::builder()
                .msg_type(Type::Signal)
                .interface("org.freedesktop.DBus")?
                .member("NameOwnerChanged")?
                .arg0ns(ROOT)?
                .build(),
        ] {
            streams.push(MessageStream::for_match_rule(rule, &bus, None).await?);
        }
        let (tx, events) = mpsc::channel(1);
        tokio::spawn(async move {
            let mut signals = stream::select_all(streams);
            loop {
                tokio::select! {
                    _ = tx.closed() => break,
                    msg = signals.next() => match msg {
                        Some(Ok(_)) => { let _ = tx.try_send(()); }
                        _ => break,
                    }
                }
            }
        });
        Ok(Self {
            bus,
            events,
            current: String::new(),
            cache: Cache::default(),
        })
    }

    async fn select(&mut self) -> Result<Option<Player>> {
        let names = zbus::fdo::DBusProxy::new(&self.bus)
            .await?
            .list_names()
            .await?;
        let mut names: Vec<_> = names
            .into_iter()
            .map(|s| s.to_string())
            .filter(|s| s.starts_with("org.mpris.MediaPlayer2."))
            .collect();
        names.sort();
        let bus = &self.bus;
        let mut players = stream::iter(names)
            .map(|name| async move {
                let msg = bus
                    .call_method(Some(name.as_str()), PATH, Some(PROPS), "GetAll", &(PLAYER,))
                    .await
                    .ok()?;
                parse(name, msg.body().deserialize().ok()?)
            })
            .buffered(8);
        let mut selected = None;
        let mut best = None;
        while let Some(player) = players.next().await {
            let Some(player) = player else { continue };
            let rank = (
                player.state.playback_state == "playing",
                player.state.active,
                player.name == self.current,
            );
            if Some(rank) > best {
                best = Some(rank);
                selected = Some(player);
            }
        }
        self.current = selected
            .as_ref()
            .map(|p| p.name.clone())
            .unwrap_or_default();
        Ok(selected)
    }
}

#[async_trait]
impl MediaProvider for Mpris {
    fn backend(&self) -> &'static str {
        "mpris"
    }

    async fn changed(&mut self) {
        if self.events.recv().await.is_none() {
            std::future::pending().await
        }
    }

    async fn state(&mut self) -> Result<MediaState> {
        let Some(mut p) = self.select().await? else {
            return Ok(MediaState::stopped());
        };
        if p.state.active {
            if let Ok(reply) = self
                .bus
                .call_method(
                    Some(p.name.as_str()),
                    PATH,
                    Some(PROPS),
                    "Get",
                    &(ROOT, "Identity"),
                )
                .await
            {
                if let Ok(identity) = reply
                    .body()
                    .deserialize::<OwnedValue>()
                    .and_then(|v| Ok(String::try_from(v)?))
                {
                    p.state.app = identity;
                }
            }
            self.cache.attach(&p.art, &mut p.state).await;
            p.state.extrapolate(speaker_protocol::now_ms());
        }
        Ok(p.state)
    }

    async fn command(&mut self, cmd: &MediaCommand) -> Result<()> {
        let method = match cmd.command.as_str() {
            "play" => "Play",
            "pause" => "Pause",
            "play_pause" => "PlayPause",
            "next" => "Next",
            "previous" => "Previous",
            "stop" => "Stop",
            "seek" => "SetPosition",
            "sync" => return Ok(()),
            _ => bail!("unsupported MPRIS command"),
        };
        let player = self.select().await?.context("no MPRIS player")?;
        let dest = Some(player.name.as_str());
        if method == "SetPosition" {
            let id = player.track.context("missing mpris:trackid")?;
            ensure!(cmd.position_ms >= 0, "negative position");
            let us = cmd
                .position_ms
                .checked_mul(1000)
                .context("position overflow")?;
            self.bus
                .call_method(dest, PATH, Some(PLAYER), method, &(id, us))
                .await?;
        } else {
            self.bus
                .call_method(dest, PATH, Some(PLAYER), method, &())
                .await?;
        }
        Ok(())
    }
}
