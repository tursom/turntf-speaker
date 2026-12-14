use super::{active, artwork, windows_time, MediaCommand, MediaProvider, MediaState};
use anyhow::{bail, ensure, Context, Result};
use async_trait::async_trait;
use speaker_protocol::now_ms;
use tokio::sync::{mpsc, oneshot};
use windows::{
    Foundation::TypedEventHandler,
    Media::Control::{
        GlobalSystemMediaTransportControlsSession as Session,
        GlobalSystemMediaTransportControlsSessionManager as Manager,
        GlobalSystemMediaTransportControlsSessionMediaProperties as Properties,
        GlobalSystemMediaTransportControlsSessionPlaybackStatus as Status,
    },
    Storage::Streams::{Buffer, DataReader, InputStreamOptions},
    Win32::{
        System::WinRT::{RoInitialize, RoUninitialize, RO_INIT_MULTITHREADED},
        UI::Input::KeyboardAndMouse::*,
    },
};

enum Request {
    State(oneshot::Sender<Result<MediaState>>),
    Command(MediaCommand, oneshot::Sender<Result<()>>),
}

struct Smtc {
    requests: mpsc::Sender<Request>,
    events: mpsc::Receiver<()>,
}

pub async fn open() -> Result<Box<dyn MediaProvider>> {
    let (tx, events) = mpsc::channel(1);
    let (requests, mut rx) = mpsc::channel(1);
    let (ready, init) = oneshot::channel();
    // WinRT initialization and all interface releases must stay on this thread.
    std::thread::Builder::new()
        .name("speaker-smtc".into())
        .spawn(move || {
            if let Err(e) = unsafe { RoInitialize(RO_INIT_MULTITHREADED) } {
                let _ = ready.send(Err(anyhow::Error::from(e)));
                return;
            }
            match Manager::RequestAsync().and_then(|op| op.join()) {
                Err(e) => {
                    let _ = ready.send(Err(e.into()));
                }
                Ok(manager) => {
                    let notify = tx.clone();
                    let token = manager
                        .CurrentSessionChanged(&TypedEventHandler::new(move |_, _| {
                            let _ = notify.try_send(());
                            Ok(())
                        }))
                        .ok();
                    let mut watched = manager
                        .GetCurrentSession()
                        .ok()
                        .map(|s| Subscriptions::new(s, &tx));
                    let _ = ready.send(Ok(()));
                    while let Some(request) = rx.blocking_recv() {
                        // WinRT returns a null interface when there is no current session.
                        let current = manager.GetCurrentSession().ok();
                        if watched.as_ref().map(|s| &s.session) != current.as_ref() {
                            watched = current.map(|s| Subscriptions::new(s, &tx));
                        }
                        let session = watched.as_ref().map(|s| &s.session);
                        match request {
                            Request::State(reply) => {
                                let state = match session {
                                    Some(s) => snapshot(s),
                                    None => Ok(MediaState::stopped()),
                                };
                                let _ = reply.send(state);
                            }
                            Request::Command(cmd, reply) => {
                                let _ = reply.send(execute(session, &cmd));
                            }
                        }
                    }
                    if let Some(t) = token {
                        let _ = manager.RemoveCurrentSessionChanged(t);
                    }
                }
            }
            unsafe { RoUninitialize() };
        })?;
    init.await??;
    Ok(Box::new(Smtc { requests, events }))
}

#[async_trait]
impl MediaProvider for Smtc {
    fn backend(&self) -> &'static str {
        "smtc"
    }
    async fn state(&mut self) -> Result<MediaState> {
        let (reply, result) = oneshot::channel();
        self.requests
            .send(Request::State(reply))
            .await
            .map_err(|_| anyhow::anyhow!("SMTC worker stopped"))?;
        result.await?
    }
    async fn command(&mut self, cmd: &MediaCommand) -> Result<()> {
        let (reply, result) = oneshot::channel();
        self.requests
            .send(Request::Command(cmd.clone(), reply))
            .await
            .map_err(|_| anyhow::anyhow!("SMTC worker stopped"))?;
        result.await?
    }
    async fn changed(&mut self) {
        if self.events.recv().await.is_none() {
            std::future::pending().await
        }
    }
}

struct Subscriptions {
    session: Session,
    media: Option<i64>,
    timeline: Option<i64>,
    playback: Option<i64>,
}

impl Subscriptions {
    fn new(session: Session, tx: &mpsc::Sender<()>) -> Self {
        let media = tx.clone();
        let timeline = tx.clone();
        let playback = tx.clone();
        Self {
            media: session
                .MediaPropertiesChanged(&TypedEventHandler::new(move |_, _| {
                    let _ = media.try_send(());
                    Ok(())
                }))
                .ok(),
            timeline: session
                .TimelinePropertiesChanged(&TypedEventHandler::new(move |_, _| {
                    let _ = timeline.try_send(());
                    Ok(())
                }))
                .ok(),
            playback: session
                .PlaybackInfoChanged(&TypedEventHandler::new(move |_, _| {
                    let _ = playback.try_send(());
                    Ok(())
                }))
                .ok(),
            session,
        }
    }
}

impl Drop for Subscriptions {
    fn drop(&mut self) {
        if let Some(t) = self.media {
            let _ = self.session.RemoveMediaPropertiesChanged(t);
        }
        if let Some(t) = self.timeline {
            let _ = self.session.RemoveTimelinePropertiesChanged(t);
        }
        if let Some(t) = self.playback {
            let _ = self.session.RemovePlaybackInfoChanged(t);
        }
    }
}

fn thumbnail(props: &Properties) -> Result<artwork::Artwork> {
    let stream = props.Thumbnail()?.OpenReadAsync()?.join()?;
    let size = stream.Size()?;
    ensure!(
        (1..=artwork::MAX_INPUT as u64).contains(&size),
        "invalid thumbnail size"
    );
    let buf = Buffer::Create(size as u32)?;
    let data = stream
        .ReadAsync(&buf, size as u32, InputStreamOptions::None)?
        .join()?;
    let _ = stream.Close();
    let mut bytes = vec![0; data.Length()? as usize];
    DataReader::FromBuffer(&data)?.ReadBytes(&mut bytes)?;
    artwork::process(&bytes)
}

fn snapshot(session: &Session) -> Result<MediaState> {
    let info = session.GetPlaybackInfo()?;
    let status = info.PlaybackStatus()?;
    if !matches!(status, Status::Playing | Status::Paused) {
        return Ok(MediaState::stopped());
    }
    let mut state = active(
        status == Status::Playing,
        info.PlaybackRate().and_then(|r| r.Value()).unwrap_or(1.0),
    );
    state.app = session.SourceAppUserModelId()?.to_string_lossy();
    if let Ok(time) = session.GetTimelineProperties() {
        windows_time::timeline(
            &mut state,
            time.Position()?.Duration,
            time.EndTime()?.Duration,
            time.LastUpdatedTime()?.UniversalTime,
        );
    }
    let props = session.TryGetMediaPropertiesAsync()?.join()?;
    state.title = props.Title()?.to_string_lossy();
    state.artist = props.Artist()?.to_string_lossy();
    state.album = props.AlbumTitle()?.to_string_lossy();
    if let Ok(art) = thumbnail(&props) {
        art.attach(&mut state);
    }
    state.extrapolate(now_ms());
    state.timestamp_ms = now_ms();
    Ok(state)
}

fn execute(session: Option<&Session>, cmd: &MediaCommand) -> Result<()> {
    if cmd.command == "sync" {
        return Ok(());
    }
    let Some(s) = session else {
        return send_key(&cmd.command);
    };
    let op = match cmd.command.as_str() {
        "play" => s.TryPlayAsync(),
        "pause" => s.TryPauseAsync(),
        "play_pause" => s.TryTogglePlayPauseAsync(),
        "next" => s.TrySkipNextAsync(),
        "previous" => s.TrySkipPreviousAsync(),
        "stop" => s.TryStopAsync(),
        "seek" => s.TryChangePlaybackPositionAsync(
            windows_time::seek_ticks(cmd.position_ms).context("invalid seek position")?,
        ),
        _ => bail!("unsupported SMTC command"),
    }?;
    ensure!(op.join()?, "SMTC rejected {}", cmd.command);
    Ok(())
}

fn send_key(cmd: &str) -> Result<()> {
    let key = match cmd {
        "play" | "pause" | "play_pause" => VK_MEDIA_PLAY_PAUSE,
        "stop" => VK_MEDIA_STOP,
        "next" => VK_MEDIA_NEXT_TRACK,
        "previous" => VK_MEDIA_PREV_TRACK,
        _ => bail!("no session for {cmd}"),
    };
    let input = |flags| INPUT {
        r#type: INPUT_KEYBOARD,
        Anonymous: INPUT_0 {
            ki: KEYBDINPUT {
                wVk: key,
                dwFlags: flags,
                ..Default::default()
            },
        },
    };
    let keys = [
        input(KEYEVENTF_EXTENDEDKEY),
        input(KEYEVENTF_EXTENDEDKEY | KEYEVENTF_KEYUP),
    ];
    // Both inputs contain initialized KEYBDINPUT records and live for the call.
    ensure!(
        unsafe { SendInput(&keys, std::mem::size_of::<INPUT>() as i32) } == 2,
        "SendInput failed"
    );
    Ok(())
}
