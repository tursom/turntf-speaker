// Adapted from tursom/turntf-rs 0bb35dc (MIT), src/client.rs and src/store.rs.
use std::collections::{HashMap, VecDeque};
use std::fmt;

use anyhow::{bail, ensure, Context, Result};
use futures_util::{SinkExt, StreamExt};
use prost::Message;
use tokio::net::TcpStream;
use tokio::sync::{mpsc, oneshot};
use tokio::time::{sleep_until, timeout, Duration, Instant};
use tokio_tungstenite::tungstenite::{protocol::WebSocketConfig, Message as WsMessage};
use tokio_tungstenite::{
    connect_async_tls_with_config, Connector, MaybeTlsStream, WebSocketStream,
};
use url::Url;

use super::{Config, CursorStore, DeliveryMode, Event, Request, SessionRef, UserRef};
use crate::proto::{self, client_envelope::Body as Client, server_envelope::Body as Server};

const VERSION: &str = "client-v1alpha5";
const READ_LIMIT: usize = 1 << 20;
pub(super) type Socket = WebSocketStream<MaybeTlsStream<TcpStream>>;

impl fmt::Display for proto::Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "turntf {}: {} (request {})",
            self.code, self.message, self.request_id
        )
    }
}

impl std::error::Error for proto::Error {}

pub(super) fn permanent(error: &anyhow::Error) -> bool {
    error.downcast_ref::<proto::Error>().is_some_and(|e| {
        matches!(
            e.code.as_str(),
            "unauthorized" | "unsupported_protocol_version" | "invalid_base_url"
        )
    })
}

fn websocket_url(base: &str) -> Result<String> {
    let mut url = Url::parse(base).context("invalid base_url")?;
    match url.scheme() {
        "http" => {
            let _ = url.set_scheme("ws");
        }
        "https" => {
            let _ = url.set_scheme("wss");
        }
        "ws" | "wss" => (),
        other => bail!("unsupported base URL scheme {other:?}"),
    }
    let base_path = url.path().trim_end_matches('/');
    url.set_path(&format!("{base_path}/ws/realtime"));
    url.set_query(None);
    url.set_fragment(None);
    Ok(url.to_string())
}

async fn write_proto(socket: &mut Socket, body: Client, limit: Duration) -> Result<()> {
    let env = proto::ClientEnvelope { body: Some(body) };
    timeout(
        limit,
        socket.send(WsMessage::Binary(env.encode_to_vec().into())),
    )
    .await
    .context("turntf write timeout")??;
    Ok(())
}

async fn read_proto(socket: &mut Socket) -> Result<Server> {
    loop {
        match socket.next().await.context("websocket closed")?? {
            WsMessage::Binary(payload) => {
                return proto::ServerEnvelope::decode(payload)?
                    .body
                    .context("empty server envelope");
            }
            WsMessage::Ping(_) | WsMessage::Pong(_) => continue,
            WsMessage::Close(_) => bail!("websocket closed"),
            _ => bail!("expected binary protobuf frame"),
        }
    }
}

// Store individual (node_id, seq) pairs, not high-water marks. A bounded history
// also keeps the reconnect login below the server's 1 MiB message budget.
#[derive(Default)]
pub struct MemoryCursorStore(VecDeque<proto::MessageCursor>);

impl CursorStore for MemoryCursorStore {
    fn snapshot(&self) -> Vec<proto::MessageCursor> {
        self.0.iter().copied().collect()
    }
    fn remember(&mut self, cursor: proto::MessageCursor) {
        if !self.0.contains(&cursor) {
            if self.0.len() == 4096 {
                self.0.pop_front();
            }
            self.0.push_back(cursor);
        }
    }
}

pub(super) async fn connect(
    base: &str,
    cfg: &Config,
    cursors: &dyn CursorStore,
) -> Result<(Socket, SessionRef, UserRef)> {
    let url = websocket_url(base).map_err(|e| proto::Error {
        code: "invalid_base_url".into(),
        message: e.to_string(),
        request_id: 0,
    })?;
    let options = WebSocketConfig::default()
        .max_message_size(Some(READ_LIMIT))
        .max_frame_size(Some(READ_LIMIT));
    // Select a provider locally: the embedding app may also enable aws-lc-rs.
    let connector = if url.starts_with("wss:") {
        // Keep the desktop cross-build free of AWS-LC's native build tools.
        #[allow(deprecated)] // ring supports classical TLS, not post-quantum groups.
        let provider = rustls::crypto::ring::default_provider();
        let tls = rustls::ClientConfig::builder_with_provider(provider.into())
            .with_safe_default_protocol_versions()?
            .with_root_certificates(rustls::RootCertStore::from_iter(
                webpki_roots::TLS_SERVER_ROOTS.iter().cloned(),
            ))
            .with_no_client_auth();
        Some(Connector::Rustls(tls.into()))
    } else {
        None
    };
    let (mut socket, _) =
        connect_async_tls_with_config(url, Some(options), true, connector).await?;
    let login_name = cfg.login_name.trim().to_owned();
    let login = proto::LoginRequest {
        user: login_name.is_empty().then_some(proto::UserRef {
            node_id: cfg.node_id,
            user_id: cfg.user_id,
        }),
        login_name,
        password: cfg.password.clone(),
        seen_messages: cursors.snapshot(),
        transient_only: true,
        protocol_version: VERSION.into(),
    };
    write_proto(&mut socket, Client::Login(login), cfg.request_timeout).await?;
    match read_proto(&mut socket).await? {
        Server::LoginResponse(response) => {
            if response.protocol_version != VERSION {
                return Err(proto::Error {
                    code: "unsupported_protocol_version".into(),
                    message: format!("expected {VERSION}, got {:?}", response.protocol_version),
                    request_id: 0,
                }
                .into());
            }
            let session = response.session_ref.context("login missing session_ref")?;
            ensure!(
                session.serving_node_id != 0 && !session.session_id.is_empty(),
                "invalid session_ref"
            );
            Ok((
                socket,
                SessionRef {
                    serving_node_id: session.serving_node_id,
                    session_id: session.session_id,
                },
                response
                    .user
                    .map(|u| UserRef {
                        node_id: u.node_id,
                        user_id: u.user_id,
                    })
                    .unwrap_or_default(),
            ))
        }
        Server::Error(e) => Err(e.into()),
        _ => bail!("expected login_response or error"),
    }
}

fn deliver(
    events: &mpsc::Sender<Event>,
    sender: Option<proto::UserRef>,
    body: Vec<u8>,
) -> Result<()> {
    let sender = sender.context("missing sender")?;
    let sender = UserRef {
        node_id: sender.node_id,
        user_id: sender.user_id,
    };
    // Consumers can be waiting for an RPC on this socket. Never block the
    // response reader behind a full event queue.
    events
        .try_send(Event::Packet { sender, body })
        .context("turntf event queue unavailable")?;
    Ok(())
}

pub(super) async fn serve(
    socket: &mut Socket,
    cfg: &Config,
    events: &mpsc::Sender<Event>,
    mut requests: mpsc::Receiver<Request>,
    cursors: &mut dyn CursorStore,
) -> Result<()> {
    let mut pending = HashMap::<u64, oneshot::Sender<Result<()>>>::new();
    let mut id = 0;
    let mut ping = None;
    let mut deadline = Instant::now() + cfg.ping_interval;
    loop {
        tokio::select! {
            _ = sleep_until(deadline) => {
                ensure!(ping.is_none(), "turntf pong timeout");
                pending.retain(|_, tx| !tx.is_closed());
                id += 1;
                write_proto(socket, Client::Ping(proto::Ping { request_id: id }), cfg.request_timeout).await?;
                ping = Some(id);
                deadline = Instant::now() + cfg.request_timeout;
            }
            Some(req) = requests.recv() => {
                if req.reply.is_closed() { continue; }
                if pending.len() >= 1024 {
                    pending.retain(|_, tx| !tx.is_closed());
                    if pending.len() >= 1024 {
                        let _ = req.reply.send(Err(anyhow::anyhow!("too many pending requests")));
                        continue;
                    }
                }
                id += 1;
                let mode = match req.mode {
                    DeliveryMode::BestEffort => proto::ClientDeliveryMode::BestEffort,
                    DeliveryMode::RouteRetry => proto::ClientDeliveryMode::RouteRetry,
                };
                let request = proto::SendMessageRequest {
                    request_id: id,
                    target: Some(proto::UserRef { node_id: req.target.node_id, user_id: req.target.user_id }),
                    body: req.body,
                    delivery_kind: proto::ClientDeliveryKind::Transient as i32,
                    delivery_mode: mode as i32,
                    sync_mode: 0,
                    target_session: None,
                };
                write_proto(socket, Client::SendMessage(request), cfg.request_timeout).await?;
                pending.insert(id, req.reply);
            }
            frame = read_proto(socket) => match frame? {
                Server::Pong(pong) if ping == Some(pong.request_id) => {
                    ping = None;
                    deadline = Instant::now() + cfg.ping_interval;
                }
                Server::PacketPushed(push) => {
                    let packet = push.packet.context("missing packet")?;
                    deliver(events, packet.sender, packet.body)?;
                }
                Server::MessagePushed(push) => {
                    let msg = push.message.context("missing message")?;
                    deliver(events, msg.sender, msg.body)?;
                    let cursor = proto::MessageCursor { node_id: msg.node_id, seq: msg.seq };
                    cursors.remember(cursor);
                    write_proto(socket, Client::AckMessage(proto::AckMessage { cursor: Some(cursor) }), cfg.request_timeout).await?;
                }
                Server::SendMessageResponse(response) => {
                    if let Some(reply) = pending.remove(&response.request_id) {
                        let result = match response.body {
                            Some(proto::send_message_response::Body::TransientAccepted(_)) => Ok(()),
                            _ => Err(anyhow::anyhow!("missing transient_accepted in send response")),
                        };
                        let _ = reply.send(result);
                    }
                }
                Server::Error(err) => {
                    if let Some(reply) = pending.remove(&err.request_id) {
                        let _ = reply.send(Err(err.into()));
                    } else if err.request_id == 0 || ping == Some(err.request_id) {
                        return Err(err.into());
                    }
                }
                _ => (), // unrelated RPCs, stream frames, or late replies
            }
        }
    }
}

#[test]
fn realtime_url_keeps_proxy_prefix_and_removes_query() {
    assert_eq!(
        websocket_url("https://example.org/prefix///?unused=1#test").unwrap(),
        "wss://example.org/prefix/ws/realtime"
    );
}
