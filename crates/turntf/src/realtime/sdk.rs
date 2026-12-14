use std::sync::Arc;

use anyhow::{anyhow, ensure, Context, Result};
use futures_util::{future::BoxFuture, stream::FuturesUnordered, FutureExt, StreamExt};
use tokio::sync::{mpsc, oneshot};
use tokio::time::{timeout_at, Instant};
use turntf_sdk::{self as sdk, ClientEvent};

use super::{
    Config, CursorStore, DeliveryMode, Event, Login, MessageCursor, Request, ServerError, UserRef,
};

// Match the pinned SDK's writer capacity. Multiple blocked writers can wake
// out of order, so leave excess packets in our FIFO until an RPC completes.
const MAX_IN_FLIGHT: usize = 64;

impl From<sdk::UserRef> for UserRef {
    fn from(user: sdk::UserRef) -> Self {
        Self {
            node_id: user.node_id,
            user_id: user.user_id,
        }
    }
}

impl From<UserRef> for sdk::UserRef {
    fn from(user: UserRef) -> Self {
        Self {
            node_id: user.node_id,
            user_id: user.user_id,
        }
    }
}

fn error(err: sdk::Error) -> anyhow::Error {
    match err {
        sdk::Error::Server(e) => ServerError {
            code: e.code,
            message: e.server_message,
            request_id: e.request_id,
        }
        .into(),
        sdk::Error::Protocol(e)
            if e.protocol_message
                .starts_with("unsupported login response protocol version") =>
        {
            ServerError {
                code: "unsupported_protocol_version".into(),
                message: e.protocol_message,
                request_id: 0,
            }
            .into()
        }
        other => other.into(),
    }
}

pub(super) fn permanent(error: &anyhow::Error) -> bool {
    error.downcast_ref::<ServerError>().is_some_and(|e| {
        matches!(
            e.code.as_str(),
            "unauthorized" | "unsupported_protocol_version" | "invalid_base_url"
        )
    })
}

// The SDK persists before it ACKs and broadcasts Message. Hand off to the
// supervisor here so a rejected event never advances the cursor or gets ACKed.
struct Push {
    message: sdk::Message,
    saved: oneshot::Sender<()>,
}

struct Store {
    seen: Vec<MessageCursor>,
    pushes: mpsc::Sender<Push>,
}

impl sdk::CursorStore for Store {
    fn load_seen_messages<'a: 'f, 'f>(
        &'a self,
    ) -> BoxFuture<'f, Result<Vec<sdk::MessageCursor>, sdk::BoxError>> {
        Box::pin(async {
            Ok(self
                .seen
                .iter()
                .map(|c| sdk::MessageCursor {
                    recipient: c.recipient.into(),
                    node_id: c.node_id,
                    seq: c.seq,
                })
                .collect())
        })
    }

    fn save_message<'a: 'f, 'f>(
        &'a self,
        message: sdk::Message,
    ) -> BoxFuture<'f, Result<(), sdk::BoxError>> {
        Box::pin(async move {
            let (saved, done) = oneshot::channel();
            self.pushes
                .send(Push { message, saved })
                .await
                .map_err(|_| "turntf disconnected")?;
            done.await?;
            Ok(())
        })
    }

    fn save_cursor<'a: 'f, 'f>(
        &'a self,
        _: sdk::MessageCursor,
    ) -> BoxFuture<'f, Result<(), sdk::BoxError>> {
        // Already recorded with the event in save_message. Each dial gets a fresh snapshot.
        Box::pin(async { Ok(()) })
    }
}

pub(super) struct Connection {
    client: sdk::Client,
    subscription: Option<sdk::ClientSubscription>,
    pushes: mpsc::Receiver<Push>,
}

impl Connection {
    pub(super) fn new(base: &str, cfg: &Config, cursors: &dyn CursorStore) -> Result<Self> {
        if !url::Url::parse(base)
            .is_ok_and(|url| matches!(url.scheme(), "http" | "https" | "ws" | "wss"))
        {
            return Err(ServerError {
                code: "invalid_base_url".into(),
                message: "invalid or unsupported base URL".into(),
                request_id: 0,
            }
            .into());
        }
        // hashed_password is the SDK's verbatim wire-value constructor, even for plain credentials.
        let password = sdk::hashed_password(cfg.password.clone());
        let mut config = if cfg.login_name.trim().is_empty() {
            sdk::Config::new(
                base,
                sdk::Credentials {
                    node_id: cfg.node_id,
                    user_id: cfg.user_id,
                    password,
                },
            )
        } else {
            sdk::Config::new_with_login_name(base, cfg.login_name.trim(), password)
        };
        let (tx, pushes) = mpsc::channel(1);
        config.cursor_store = Arc::new(Store {
            seen: cursors.snapshot(),
            pushes: tx,
        });
        config.reconnect = false;
        config.realtime_stream = true;
        config.transient_only = true;
        config.ack_messages = true;
        config.request_timeout = cfg.request_timeout;
        config.ping_interval = cfg.ping_interval;
        Ok(Self {
            client: sdk::Client::new(config).map_err(error)?,
            subscription: None,
            pushes,
        })
    }

    pub(super) async fn connect(&mut self, base: &str) -> Result<Login> {
        self.subscription = Some(self.client.subscribe().await);
        self.client.connect().await.map_err(error)?;
        let info = self
            .client
            .current_login()
            .await
            .context("turntf disconnected")?;
        Ok(Login {
            user: UserRef {
                node_id: info.user.node_id,
                user_id: info.user.user_id,
            },
            session: info.session_ref,
            base_url: base.to_owned(),
        })
    }

    pub(super) async fn close(&self) {
        let _ = self.client.close().await;
    }

    pub(super) async fn serve(
        &mut self,
        events: &mpsc::Sender<Event>,
        mut requests: mpsc::Receiver<Request>,
        cursors: &mut dyn CursorStore,
    ) -> Result<()> {
        let mut subscription = self.subscription.take().context("turntf not connected")?;
        let mut pending = FuturesUnordered::new();
        loop {
            tokio::select! {
                biased;
                // Drain earlier SDK packets before admitting a durable push.
                event = subscription.next() => match event.context("turntf disconnected")?? {
                    ClientEvent::Packet(packet) => deliver_packet(events, packet)?,
                    // Legacy TTS packets still carry the original body. Dedicated frames do not.
                    ClientEvent::Stream { packet, .. } if !packet.body.is_empty() => deliver_packet(events, packet)?,
                    ClientEvent::Disconnect(sdk::Error::Connection(e)) if e.op.starts_with("request ") && e.cause.contains("timed out") => {
                        return Err(anyhow!("turntf pong timeout: {e}"));
                    }
                    ClientEvent::Disconnect(err) | ClientEvent::Error(err) => return Err(error(err)),
                    // Login and Message were already handed off. Dedicated streams are unrelated.
                    _ => (),
                },
                Some(Push { message, saved }) = self.pushes.recv() => {
                    ensure!(message.sender != sdk::UserRef::default(), "missing sender");
                    events.try_send(Event::Message { sender: message.sender.into(), body: message.body })
                        .context("turntf event queue unavailable")?;
                    cursors.remember(MessageCursor { recipient: message.recipient.into(), node_id: message.node_id, seq: message.seq });
                    let _ = saved.send(());
                }
                Some(()) = pending.next(), if !pending.is_empty() => (),
                Some(req) = requests.recv(), if pending.len() < MAX_IN_FLIGHT => {
                    if req.reply.is_closed() { continue; }
                    // Start in FIFO order, including registration with the SDK's
                    // bounded writer. Only subsequent polls may run out of order.
                    let mut send = Box::pin(send(&self.client, req));
                    if tokio::task::unconstrained(send.as_mut()).now_or_never().is_none() {
                        pending.push(send);
                    }
                }
            }
        }
    }
}

fn deliver_packet(events: &mpsc::Sender<Event>, packet: sdk::Packet) -> Result<()> {
    ensure!(packet.sender != sdk::UserRef::default(), "missing sender");
    events
        .try_send(Event::Packet {
            sender: packet.sender.into(),
            body: packet.body,
        })
        .context("turntf event queue unavailable")?;
    Ok(())
}

async fn send(client: &sdk::Client, req: Request) {
    let mode = match req.mode {
        DeliveryMode::BestEffort => sdk::DeliveryMode::BestEffort,
        DeliveryMode::RouteRetry => sdk::DeliveryMode::RouteRetry,
    };
    let mut reply = req.reply;
    let result = if Instant::now() >= req.expires {
        Err(anyhow!("turntf send timed out"))
    } else {
        tokio::select! {
            biased;
            _ = reply.closed() => return,
            result = timeout_at(req.expires, client.send_packet(req.target.into(), req.body, mode)) => {
                result.context("turntf send timed out").and_then(|r| r.map(|_| ()).map_err(error))
            }
        }
    };
    let _ = reply.send(result);
}
