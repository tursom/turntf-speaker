//! Transient packets over /ws/realtime.
// Adapted from tursom/turntf-rs 0bb35dc (MIT), src/{types,client,store}.rs.

use std::time::Duration;

use anyhow::{ensure, Context, Result};
use tokio::sync::{mpsc, oneshot, watch};
use tokio::time::{sleep, timeout};
use tokio_tungstenite::tungstenite::protocol::{frame::coding::CloseCode, CloseFrame};

#[cfg(test)]
mod tests;
mod wire;

pub use crate::proto::{Error as ServerError, MessageCursor};
pub use wire::MemoryCursorStore;

/// Access is serialized by the connection supervisor. Implementations must not block.
pub trait CursorStore: Send + Sync + 'static {
    fn snapshot(&self) -> Vec<MessageCursor>;
    fn remember(&mut self, cursor: MessageCursor);
}

#[derive(Clone, Default)]
pub struct Config {
    pub base_urls: Vec<String>,
    pub node_id: i64,
    pub user_id: i64,
    pub login_name: String,
    /// The configured wire value, verbatim for both plain and hashed credentials.
    pub password: String,
    pub request_timeout: Duration,
    pub ping_interval: Duration,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Hash)]
pub struct UserRef {
    pub node_id: i64,
    pub user_id: i64,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Hash)]
pub struct SessionRef {
    pub serving_node_id: i64,
    pub session_id: String,
}

#[derive(Clone, Debug)]
pub struct Login {
    pub user: UserRef,
    pub session: SessionRef,
    pub base_url: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DeliveryMode {
    RouteRetry,
    BestEffort,
}

#[derive(Debug)]
pub enum Event {
    Login(Login),
    Disconnected(String),
    Fatal(String),
    Packet { sender: UserRef, body: Vec<u8> },
}

struct Request {
    target: UserRef,
    body: Vec<u8>,
    mode: DeliveryMode,
    reply: oneshot::Sender<Result<()>>,
}

#[derive(Clone)]
struct Active {
    login: Login,
    tx: mpsc::Sender<Request>,
}

pub struct Receipt {
    expires: tokio::time::Instant,
    result: oneshot::Receiver<Result<()>>,
}

impl Receipt {
    pub fn try_result(&mut self) -> Option<Result<()>> {
        match self.result.try_recv() {
            Ok(result) => Some(result),
            Err(oneshot::error::TryRecvError::Closed) => {
                Some(Err(anyhow::anyhow!("turntf disconnected")))
            }
            Err(_) if tokio::time::Instant::now() >= self.expires => {
                Some(Err(anyhow::anyhow!("turntf send timed out")))
            }
            Err(_) => None,
        }
    }
}

#[derive(Clone)]
pub struct Bus {
    active: watch::Receiver<Option<Active>>,
    stopping: watch::Sender<bool>,
    request_timeout: Duration,
}

impl Bus {
    pub fn current_login(&self) -> Option<Login> {
        self.active
            .borrow()
            .as_ref()
            .map(|active| active.login.clone())
    }

    /// Enqueue immediately, preserving packet order without waiting one RTT per audio frame.
    pub fn try_best_effort(
        &self,
        session: &SessionRef,
        target: UserRef,
        body: Vec<u8>,
    ) -> Result<Receipt> {
        ensure!(
            target.node_id != 0 && target.user_id != 0 && !body.is_empty(),
            "invalid packet"
        );
        let active = self.active.borrow();
        let active = active.as_ref().context("turntf not connected")?;
        ensure!(&active.login.session == session, "stale turntf session");
        let (reply, result) = oneshot::channel();
        active
            .tx
            .try_send(Request {
                target,
                body,
                mode: DeliveryMode::BestEffort,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("turntf send queue unavailable"))?;
        Ok(Receipt {
            expires: tokio::time::Instant::now() + self.request_timeout,
            result,
        })
    }

    /// Interrupt the current connection, dial or backoff. Coalesce repeated requests.
    pub fn reconnect(&self) {
        self.stopping.send_if_modified(|closed| !*closed);
    }

    pub async fn close(&self) {
        self.stopping.send_replace(true);
        self.stopping.closed().await;
    }

    /// Both modes wait for the server's transient_accepted (not peer receipt).
    pub async fn send(&self, target: UserRef, body: Vec<u8>, mode: DeliveryMode) -> Result<()> {
        ensure!(target.node_id != 0 && target.user_id != 0, "invalid target");
        ensure!(!body.is_empty(), "body is required");
        let tx = self
            .active
            .borrow()
            .as_ref()
            .map(|active| active.tx.clone())
            .context("turntf not connected")?;
        let (reply, result) = oneshot::channel();
        timeout(self.request_timeout, async {
            tx.send(Request {
                target,
                body,
                mode,
                reply,
            })
            .await
            .map_err(|_| anyhow::anyhow!("turntf disconnected"))?;
            result.await.context("turntf disconnected")?
        })
        .await
        .context("turntf send timed out")?
    }
}

pub fn start(cfg: Config) -> (Bus, mpsc::Receiver<Event>) {
    start_with_cursors(cfg, MemoryCursorStore::default())
}

pub fn start_with_cursors(
    mut cfg: Config,
    mut cursors: impl CursorStore,
) -> (Bus, mpsc::Receiver<Event>) {
    if cfg.request_timeout.is_zero() {
        cfg.request_timeout = Duration::from_secs(10);
    }
    if cfg.ping_interval.is_zero() {
        cfg.ping_interval = Duration::from_secs(10);
    }
    let (events, rx) = mpsc::channel(256);
    let (active, session) = watch::channel(None);
    let (stopping, mut control) = watch::channel(false);
    let bus = Bus {
        active: session,
        stopping,
        request_timeout: cfg.request_timeout,
    };
    tokio::spawn(async move {
        let mut next = 0;
        loop {
            let attempt = tokio::select! {
                biased;
                changed = control.changed() => {
                    if changed.is_err() || *control.borrow_and_update() { break; }
                    continue;
                }
                _ = events.closed() => break,
                result = dial_cluster(&cfg, &events, &cursors, &mut next) => result,
            };
            let (mut socket, login) = match attempt {
                Ok(connection) => connection,
                Err(err) => {
                    tokio::select! {
                        _ = events.send(Event::Fatal(format!("{err:#}"))) => (),
                        _ = control.wait_for(|stop| *stop) => (),
                    }
                    break;
                }
            };
            let reason = tokio::select! {
                biased;
                changed = control.changed() => {
                    if changed.is_err() || *control.borrow_and_update() { None }
                    else { Some("reconnect requested".into()) }
                }
                _ = events.closed() => None,
                result = async {
                    let (tx, rx) = mpsc::channel(128);
                    let permit = events.reserve().await?;
                    active.send_replace(Some(Active{tx,login:login.clone()}));
                    permit.send(Event::Login(login));
                    wire::serve(&mut socket, &cfg, &events, rx, &mut cursors).await
                } => Some(result.err().map_or_else(|| "turntf disconnected".into(), |e| format!("{e:#}"))),
            };
            active.send_replace(None);
            let normal = CloseFrame {
                code: CloseCode::Normal,
                reason: Default::default(),
            };
            let _ = timeout(Duration::from_millis(250), socket.close(Some(normal))).await;
            let Some(reason) = reason else { break };
            tokio::select! {
                _ = events.send(Event::Disconnected(reason)) => (),
                _ = control.wait_for(|stop| *stop) => break,
            }
        }
    });
    (bus, rx)
}

async fn dial_cluster(
    cfg: &Config,
    events: &mpsc::Sender<Event>,
    cursors: &dyn CursorStore,
    next: &mut usize,
) -> Result<(wire::Socket, Login)> {
    let mut urls = Vec::new();
    for base in &cfg.base_urls {
        let base = base.trim().trim_end_matches('/');
        if !base.is_empty() && !urls.contains(&base) {
            urls.push(base);
        }
    }
    ensure!(!urls.is_empty(), "turntf.base_url is required");
    ensure!(!cfg.password.trim().is_empty(), "password is required");
    let valid_selector = if cfg.login_name.trim().is_empty() {
        cfg.node_id != 0 && cfg.user_id != 0
    } else {
        cfg.node_id == 0 && cfg.user_id == 0
    };
    ensure!(
        valid_selector,
        "exactly one of (node_id, user_id) or login_name is required"
    );
    let dial_timeout = cfg.request_timeout.min(Duration::from_secs(5));
    let mut delay = Duration::from_secs(1);
    loop {
        let mut permanent = 0;
        for _ in 0..urls.len() {
            let base = urls[*next];
            *next = (*next + 1) % urls.len();
            let attempt = timeout(dial_timeout, wire::connect(base, cfg, cursors))
                .await
                .context("turntf login timed out")
                .and_then(|r| r);
            match attempt {
                Ok((socket, session, user)) => {
                    return Ok((
                        socket,
                        Login {
                            user,
                            session,
                            base_url: base.to_owned(),
                        },
                    ));
                }
                Err(err) => {
                    if wire::permanent(&err) {
                        permanent += 1;
                        if permanent == urls.len() {
                            return Err(err);
                        }
                    }
                    events.send(Event::Disconnected(format!("{err:#}"))).await?;
                }
            }
        }
        sleep(delay).await;
        delay = (delay * 2).min(Duration::from_secs(30));
    }
}
