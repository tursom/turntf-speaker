use super::*;
use std::process::Stdio;
use tokio::{
    io::{AsyncBufReadExt, BufReader},
    process::Command,
    time::timeout,
};
use zbus::zvariant::{ObjectPath, Value};

struct Mock {
    playing: bool,
    calls: mpsc::Sender<(String, i64)>,
}

#[zbus::interface(name = "org.mpris.MediaPlayer2.Player")]
impl Mock {
    #[zbus(property)]
    fn playback_status(&self) -> &str {
        if self.playing {
            "Playing"
        } else {
            "Paused"
        }
    }
    #[zbus(property)]
    fn position(&self) -> i64 {
        12_345_000
    }
    #[zbus(property)]
    fn rate(&self) -> f64 {
        1.5
    }
    #[zbus(property)]
    fn metadata(&self) -> Props {
        let track = ObjectPath::try_from("/track/123").unwrap();
        [
            ("mpris:trackid", Value::from(track)),
            ("mpris:length", Value::from(180_000_000i64)),
            ("xesam:title", Value::from("Track")),
            ("xesam:artist", Value::from(vec!["A", "B"])),
        ]
        .into_iter()
        .map(|(k, v)| (k.into(), v.try_into().unwrap()))
        .collect()
    }
    async fn set_position(&self, track: OwnedObjectPath, pos: i64) {
        self.calls.send((track.to_string(), pos)).await.unwrap();
    }
    async fn play_pause(&self) {
        self.calls.send(("toggle".into(), 0)).await.unwrap();
    }
}

#[tokio::test]
async fn private_session_events_selection_and_commands() -> Result<()> {
    let mut daemon = match Command::new("dbus-daemon")
        .args(["--session", "--nofork", "--print-address=1"])
        .kill_on_drop(true)
        .stdout(Stdio::piped())
        .spawn()
    {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        result => result?,
    };
    let stdout = daemon.stdout.take().unwrap();
    let address = BufReader::new(stdout)
        .lines()
        .next_line()
        .await?
        .context("no D-Bus address")?;
    let connect = || {
        Builder::address(address.as_str())
            .unwrap()
            .method_timeout(Duration::from_secs(2))
    };
    let mut provider = Mpris::connect(connect().build().await?).await?;
    assert!(!provider.state().await?.active);
    let (dummy, _other) = mpsc::channel(1);
    let _paused = connect()
        .name("org.mpris.MediaPlayer2.a")?
        .serve_at(
            PATH,
            Mock {
                playing: false,
                calls: dummy,
            },
        )?
        .build()
        .await?;
    let wait = Duration::from_secs(2);
    timeout(wait, provider.changed())
        .await
        .context("appearing player")?;
    assert_eq!(provider.state().await?.playback_state, "paused");
    let (calls, mut rx) = mpsc::channel(2);
    let service = connect()
        .name("org.mpris.MediaPlayer2.b")?
        .serve_at(
            PATH,
            Mock {
                playing: true,
                calls,
            },
        )?
        .build()
        .await?;
    timeout(wait, provider.changed()).await?;
    let state = provider.state().await?;
    assert_eq!(state.app, "b");
    assert_eq!(state.playback_rate, 1.5);
    assert_eq!(state.title, "Track");
    assert_eq!(state.artist, "A, B");
    assert_eq!(state.duration_ms, 180000);
    assert!(state.position_ms >= 12345);
    provider
        .command(&MediaCommand {
            command: "seek".into(),
            position_ms: 4501,
        })
        .await?;
    assert_eq!(
        timeout(wait, rx.recv()).await?,
        Some(("/track/123".into(), 4_501_000))
    );
    provider
        .command(&MediaCommand {
            command: "play_pause".into(),
            position_ms: 0,
        })
        .await?;
    assert_eq!(timeout(wait, rx.recv()).await?, Some(("toggle".into(), 0)));
    assert!(timeout(Duration::from_millis(20), provider.changed())
        .await
        .is_err());
    service
        .emit_signal(None::<&str>, PATH, PLAYER, "Seeked", &(123_000i64,))
        .await?;
    timeout(wait, provider.changed()).await.context("Seeked")?;
    service
        .emit_signal(
            None::<&str>,
            PATH,
            PROPS,
            "PropertiesChanged",
            &(PLAYER, Props::new(), vec!["Rate"]),
        )
        .await?;
    timeout(wait, provider.changed())
        .await
        .context("PropertiesChanged")?;
    service.release_name("org.mpris.MediaPlayer2.b").await?;
    timeout(wait, provider.changed())
        .await
        .context("disappearing player")?;
    assert_eq!(provider.state().await?.app, "a");
    daemon.kill().await?;
    Ok(())
}
