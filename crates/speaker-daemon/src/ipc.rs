//! HTTP/1 over a local-only transport. The daemon owns module state; connections
//! only decode requests and wait for completion (including device restoration).
use anyhow::{bail, Context, Result};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{
    body::{Bytes, Incoming},
    service::service_fn,
    Method, Request, Response, StatusCode,
};
use hyper_util::rt::TokioIo;
use serde_json::{json, Value};
use std::{convert::Infallible, fs, path::Path, time::Duration};
use tokio::{
    sync::{mpsc, oneshot},
    task::JoinSet,
    time::timeout,
};

pub enum Operation {
    Status(bool),
    Logs,
    Shutdown,
    Module {
        id: String,
        op: String,
        params: Value,
    },
}
pub struct Call {
    pub op: Operation,
    pub response: oneshot::Sender<Result<Value>>,
}

#[cfg(unix)]
type Listener = tokio::net::UnixListener;
#[cfg(windows)]
type Listener = tokio::net::windows::named_pipe::NamedPipeServer;

pub struct Server {
    listener: Listener,
    path: String,
    pid: String,
    _lock: fs::File,
    connections: JoinSet<()>,
}

#[cfg(windows)]
fn pipe(path: &str, first: bool) -> std::io::Result<Listener> {
    tokio::net::windows::named_pipe::ServerOptions::new()
        .reject_remote_clients(true)
        .first_pipe_instance(first)
        .create(path)
}

#[cfg(unix)]
fn bind(path: &str) -> Result<Listener> {
    use std::os::unix::fs::{FileTypeExt, PermissionsExt};
    if let Ok(meta) = fs::symlink_metadata(path) {
        anyhow::ensure!(meta.file_type().is_socket(), "not a socket: {path}");
        match std::os::unix::net::UnixStream::connect(path) {
            Ok(_) => bail!("socket already active: {path}"),
            Err(e) if e.kind() == std::io::ErrorKind::ConnectionRefused => fs::remove_file(path)?,
            Err(e) => return Err(e.into()),
        }
    }
    let listener = Listener::bind(path)?;
    fs::set_permissions(path, fs::Permissions::from_mode(0o600))?;
    Ok(listener)
}

impl Server {
    pub fn start(cfg: &speaker_config::DaemonConfig) -> Result<Self> {
        fs::create_dir_all(&cfg.state_dir)?;
        let lock = fs::File::options()
            .write(true)
            .create(true)
            .truncate(false)
            .open(Path::new(&cfg.state_dir).join("daemon.lock"))?;
        lock.try_lock()
            .context("another daemon owns this state directory")?;
        let path = cfg.socket_path.clone();
        #[cfg(unix)]
        let listener = bind(&path)?;
        #[cfg(windows)]
        let listener = pipe(&path, true)?;
        let server = Self {
            listener,
            path,
            pid: cfg.pid_file.clone(),
            _lock: lock,
            connections: JoinSet::new(),
        };
        let mut pid = tempfile::NamedTempFile::new_in(
            Path::new(&server.pid).parent().unwrap_or(Path::new(".")),
        )?;
        use std::io::Write;
        writeln!(pid, "{}", std::process::id())?;
        pid.persist(&server.pid)?;
        Ok(server)
    }

    pub async fn accept(&mut self, tx: mpsc::Sender<Call>) -> Result<()> {
        #[cfg(unix)]
        let stream = self.listener.accept().await?.0;
        #[cfg(windows)]
        let stream = {
            self.listener.connect().await?;
            std::mem::replace(&mut self.listener, pipe(&self.path, false)?)
        };
        while self.connections.try_join_next().is_some() {}
        if self.connections.len() < 64 {
            self.connections.spawn(async move {
                let service = service_fn(move |req| serve(req, tx.clone()));
                let conn = hyper::server::conn::http1::Builder::new()
                    .keep_alive(false)
                    .serve_connection(TokioIo::new(stream), service);
                let _ = timeout(Duration::from_secs(20), conn).await;
            });
        }
        Ok(())
    }

    pub async fn drain(&mut self) {
        let _ = timeout(Duration::from_secs(1), async {
            while self.connections.join_next().await.is_some() {}
        })
        .await;
    }
}

impl Drop for Server {
    fn drop(&mut self) {
        #[cfg(unix)]
        let _ = fs::remove_file(&self.path);
        let _ = fs::remove_file(&self.pid);
    }
}

async fn handle(
    req: Request<Incoming>,
    tx: mpsc::Sender<Call>,
    status: &mut StatusCode,
) -> Result<Value> {
    let path = req.uri().path();
    let op = match (req.method(), path) {
        (&Method::GET, "/v1/status") => Operation::Status(
            !req.uri()
                .query()
                .unwrap_or_default()
                .split('&')
                .any(|p| p == "logs=0"),
        ),
        (&Method::GET, "/v1/logs") => Operation::Logs,
        (&Method::POST, "/v1/shutdown") => Operation::Shutdown,
        (&Method::POST, path) if path.starts_with("/v1/modules/") => {
            let parts: Vec<_> = path[12..].trim_matches('/').split('/').collect();
            let [id, op] = parts.as_slice() else {
                *status = StatusCode::NOT_FOUND;
                bail!("invalid module path")
            };
            let (id, op) = (id.to_string(), op.to_string());
            if !matches!(op.as_str(), "enable" | "disable" | "action") {
                *status = StatusCode::NOT_FOUND;
                bail!("unknown module operation")
            }
            let params = if op == "action" {
                let bytes = Limited::new(req.into_body(), 65536)
                    .collect()
                    .await
                    .map_err(|e| anyhow::anyhow!("{e}"))?
                    .to_bytes();
                serde_json::from_slice(&bytes)?
            } else {
                Value::Null
            };
            Operation::Module { id, op, params }
        }
        _ if matches!(path, "/v1/status" | "/v1/logs" | "/v1/shutdown")
            || path.starts_with("/v1/modules/") =>
        {
            *status = StatusCode::METHOD_NOT_ALLOWED;
            bail!("method not allowed")
        }
        _ => {
            *status = StatusCode::NOT_FOUND;
            bail!("unknown path")
        }
    };
    let (response, rx) = oneshot::channel();
    tx.send(Call { op, response })
        .await
        .map_err(|_| anyhow::anyhow!("daemon stopping"))?;
    rx.await?
}

async fn serve(
    req: Request<Incoming>,
    tx: mpsc::Sender<Call>,
) -> Result<Response<Full<Bytes>>, Infallible> {
    let mut status = StatusCode::BAD_REQUEST;
    let (status, data) = match handle(req, tx, &mut status).await {
        Ok(value) => (StatusCode::OK, value),
        Err(e) => (status, json!({"ok":false,"error":e.to_string()})),
    };
    Ok(Response::builder()
        .status(status)
        .header("Content-Type", "application/json")
        .body(Full::new(Bytes::from(data.to_string())))
        .unwrap())
}

pub async fn request(socket: &str, path: &str, body: Option<Value>) -> Result<Value> {
    let limit = if body.is_some() { 15 } else { 3 };
    timeout(Duration::from_secs(limit), async {
        #[cfg(unix)]
        let stream = tokio::net::UnixStream::connect(socket).await?;
        #[cfg(windows)]
        let stream = loop {
            match tokio::net::windows::named_pipe::ClientOptions::new().open(socket) {
                Ok(stream) => break stream,
                Err(e) if e.raw_os_error() == Some(231) => {
                    tokio::time::sleep(Duration::from_millis(25)).await
                }
                Err(e) => return Err(e.into()),
            }
        };
        let (mut sender, conn) =
            hyper::client::conn::http1::handshake(TokioIo::new(stream)).await?;
        tokio::spawn(conn);
        let req = Request::builder()
            .method(if body.is_some() {
                Method::POST
            } else {
                Method::GET
            })
            .uri(path)
            .header("Host", "localhost")
            .header("Content-Type", "application/json")
            .body(Full::new(Bytes::from(
                body.map(|v| v.to_string()).unwrap_or_default(),
            )))?;
        let response = sender.send_request(req).await?;
        let status = response.status();
        let data = Limited::new(response.into_body(), 4 << 20)
            .collect()
            .await
            .map_err(|e| anyhow::anyhow!("{e}"))?
            .to_bytes();
        let value: Value = serde_json::from_slice(&data)?;
        if !status.is_success() {
            bail!("{}", value["error"].as_str().unwrap_or("IPC error"));
        }
        Ok(value)
    })
    .await
    .context("IPC request timed out")?
}
