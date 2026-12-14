mod ipc;
mod modules;
mod p2p;
mod runtime;

use anyhow::{bail, ensure, Context, Result};
use clap::{Parser, Subcommand};
use serde_json::{json, Value};
use speaker_config::{default_config_path, expand_path, Config};
use std::{
    fs,
    io::Write,
    path::Path,
    process::{Command, Stdio},
    time::{Duration, Instant},
};
use tokio::{
    task::JoinSet,
    time::{sleep, timeout},
};
use turntf::realtime::{self, Event};

#[derive(Parser)]
#[command(
    name = "turntf-speaker",
    version,
    about = "System audio and media control over turntf"
)]
struct Args {
    #[arg(short = 'c', long, env = "TURNTF_SPEAKER_CONFIG", global = true)]
    config: Option<String>,
    #[arg(long, global = true)]
    json: bool,
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand)]
enum Cmd {
    /// Run the daemon in the foreground.
    Run {
        #[arg(long, hide = true)]
        foreground: bool,
    },
    /// Start in the background or stop and restore the output device.
    Toggle,
    Stop,
    Status,
    Module {
        #[arg(value_parser=["enable","disable","action"])]
        op: String,
        id: String,
        action: Option<String>,
        #[arg(long)]
        mode: Option<String>,
        #[arg(long)]
        position_ms: Option<i64>,
    },
    InitConfig {
        #[arg(long)]
        force: bool,
    },
    Config {
        #[arg(value_parser=["get","set"])]
        op: String,
    },
    TestConnection {
        #[arg(long)]
        stdin: bool,
    },
    Doctor,
    Version,
}

fn decode(input: Option<String>) -> Result<Config> {
    let mut cfg: Config = serde_json::from_str(&input.context("JSON input required")?)
        .context("decode config JSON")?;
    cfg.apply_defaults();
    cfg.validate()?;
    Ok(cfg)
}

async fn running(socket: &str) -> Result<Option<Value>> {
    match ipc::request(socket, "/v1/status", None).await {
        Ok(status) => Ok(Some(status)),
        Err(e)
            if e.downcast_ref::<std::io::Error>().is_some_and(|e| {
                matches!(
                    e.kind(),
                    std::io::ErrorKind::NotFound | std::io::ErrorKind::ConnectionRefused
                )
            }) =>
        {
            Ok(None)
        }
        Err(e) => Err(e),
    }
}

async fn background(cfg: &Config, path: &str) -> Result<Value> {
    let log = &cfg.daemon.log_file;
    if let Some(dir) = Path::new(log).parent() {
        fs::create_dir_all(dir)?;
    }
    let output = fs::File::options().create(true).append(true).open(log)?;
    let mut cmd = Command::new(std::env::current_exe()?);
    cmd.args(["run", "-c", path])
        .stdin(Stdio::null())
        .stdout(output.try_clone()?)
        .stderr(output);
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        cmd.process_group(0);
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x08000200); // CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP
    }
    let mut child = cmd.spawn()?;
    let start = Instant::now();
    loop {
        if let Some(status) = child.try_wait()? {
            bail!("daemon exited ({status}); see {log}");
        }
        if let Ok(Some(status)) = running(&cfg.daemon.socket_path).await {
            ensure!(
                status["pid"] == child.id(),
                "another daemon owns this socket"
            );
            // The tray stays alive, so reap its child even when stopped by a separate CLI.
            std::thread::spawn(move || {
                let _ = child.wait();
            });
            return Ok(json!({"ok":true,"running":true,"pid":status["pid"],"log":log}));
        }
        ensure!(
            start.elapsed() < Duration::from_secs(10),
            "daemon did not become ready; see {log}"
        );
        sleep(Duration::from_millis(100)).await;
    }
}

async fn connection_test(cfg: Config) -> Result<Value> {
    let mut endpoints = JoinSet::new();
    let mut probes = JoinSet::new();
    for (index, url) in cfg.turntf.base_url.iter().cloned().enumerate() {
        let mut settings = runtime::settings(&cfg);
        settings.base_urls = vec![url.clone()];
        endpoints.spawn(async move {
            let start = Instant::now();
            let wait = settings.request_timeout.min(Duration::from_secs(5));
            let (bus, mut rx) = realtime::start(settings);
            let mut result = match timeout(wait, rx.recv()).await {
                Ok(Some(Event::Login(login))) => {
                    json!({"ok":true,"status":"ok","serving_node_id":login.session.serving_node_id,"user_node_id":login.user.node_id,"user_id":login.user.user_id})
                }
                Ok(Some(Event::Fatal(e) | Event::Disconnected(e))) => {
                    let message=e.to_lowercase();
                    let status=if message.contains("unauthorized"){"unauthorized"}
                        else if message.contains("timed out") || message.contains("timeout"){"timeout"}
                        else if message.contains("tls") || message.contains("certificate"){"tls_error"}
                        else if message.contains("request 0"){"server_error"}
                        else {"unreachable"};
                    json!({"ok":false,"status":status,"error":e})
                }
                _ => json!({"ok":false,"status":"timeout","error":"login timeout"}),
            };
            result["url"] = json!(url);
            result["latency_ms"] = json!(start.elapsed().as_millis().max(1));
            drop(rx);
            bus.close().await;
            (index, result)
        });
    }
    let port = cfg.probe.default_probe_port;
    for (index, ip) in cfg.probe.fallback_lan_ips.iter().enumerate() {
        let addr = std::net::SocketAddr::new(ip.trim().parse()?, port);
        let wait = cfg.probe.timeout;
        probes.spawn(async move {
            let result = match speaker_routing::probe(addr, index as u64 + 1, wait).await {
                Ok(rtt) => {
                    json!({"ok":true,"ip":addr.ip(),"port":port,"latency_ms":rtt.as_millis()})
                }
                Err(e) => json!({"ok":false,"ip":addr.ip(),"port":port,"error":e.to_string()}),
            };
            (index, result)
        });
    }
    async fn ordered(jobs: JoinSet<(usize, Value)>) -> Vec<Value> {
        let mut values = jobs.join_all().await;
        values.sort_by_key(|v| v.0);
        values.into_iter().map(|v| v.1).collect()
    }
    let endpoints = ordered(endpoints).await;
    let count = endpoints.iter().filter(|v| v["ok"] == true).count();
    Ok(
        json!({"ok":count>0,"tested_at":chrono::Utc::now(),"summary":format!("{count}/{} turntf endpoints reachable",endpoints.len()),
        "endpoints":endpoints,"lan_probes":ordered(probes).await,"reachable_count":count,"total_count":endpoints.len()}),
    )
}

async fn dispatch(args: Args, input: Option<String>) -> Result<Value> {
    let path = args
        .config
        .filter(|s| !s.trim().is_empty())
        .map(|p| expand_path(&p))
        .unwrap_or_else(default_config_path);
    let file = Path::new(&path);
    match args.cmd {
        Cmd::Version => Ok(json!(format!(
            "turntf-speaker {}",
            env!("CARGO_PKG_VERSION")
        ))),
        Cmd::Run { .. } => {
            runtime::run(Config::load(&path)?, path).await?;
            Ok(Value::Null)
        }
        Cmd::InitConfig { force } => {
            let dir = file.parent().unwrap_or_else(|| Path::new("."));
            fs::create_dir_all(dir)?;
            let mut tmp = tempfile::NamedTempFile::new_in(dir)?;
            tmp.write_all(include_bytes!("../../../configs/pc.example.yaml"))?;
            if force {
                tmp.persist(file)?;
            } else {
                tmp.persist_noclobber(file)
                    .context("cannot create config (use --force to overwrite)")?;
            }
            Ok(json!({"ok":true,"path":path}))
        }
        Cmd::Config { op } if op == "set" => {
            let cfg = decode(input)?;
            cfg.save(&path)?;
            Ok(json!({"ok":true,"config":cfg,"path":path}))
        }
        Cmd::Config { .. } => {
            let cfg = Config::load_lenient(&path)?;
            let error = cfg.validate().err();
            Ok(
                json!({"exists":file.exists(),"valid":error.is_none(),"validation_error":error.map(|e|e.to_string()).unwrap_or_default(),"path":path,"config":cfg}),
            )
        }
        Cmd::TestConnection { stdin } => {
            connection_test(if stdin {
                decode(input)?
            } else {
                Config::load(&path)?
            })
            .await
        }
        Cmd::Doctor => {
            let cfg = Config::load_lenient(&path)?;
            let result = speaker_audio::outputs(&cfg.audio).await;
            let error = result.as_ref().err().map(|e| e.to_string());
            let devices = result.unwrap_or_default();
            let media = speaker_media::open(&cfg.media).await;
            Ok(
                json!({"config_path":path,"config_error":cfg.validate().err().map(|e|e.to_string()),"outputs":devices,
                "device":cfg.audio.device,"device_present":devices.contains(&cfg.audio.device),"output_error":error,
                "media_backend":media.as_ref().ok().map(|p|p.backend()),"media_error":media.err().map(|e|e.to_string()),
                "ffmpeg":Command::new(if cfg.audio.ffmpeg_path.is_empty(){"ffmpeg"}else{&cfg.audio.ffmpeg_path}).arg("-version").output().is_ok_and(|x|x.status.success())}),
            )
        }
        Cmd::Module {
            op,
            id,
            action,
            mode,
            position_ms,
        } => {
            ensure!(
                id.chars()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-')),
                "invalid module ID"
            );
            ensure!(op != "action" || action.is_some(), "missing action name");
            let socket = Config::load_lenient(&path)?.daemon.socket_path;
            let body = json!({"action":action,"params":{"mode":mode,"position_ms":position_ms}});
            let res = ipc::request(&socket, &format!("/v1/modules/{id}/{op}"), Some(body)).await?;
            Ok(if op == "action" {
                res["result"].clone()
            } else {
                res
            })
        }
        cmd => {
            let cfg = Config::load_lenient(&path)?;
            let socket = &cfg.daemon.socket_path;
            let status = running(socket).await?;
            if matches!(cmd, Cmd::Status) {
                return Ok(status.unwrap_or_else(||json!({"running":false,"pid":0,"uptime_sec":0,"config_path":path,"socket_path":socket,"turntf":{},"modules":[]})));
            }
            if status.is_none() && matches!(cmd, Cmd::Toggle) {
                cfg.validate()?;
                return background(&cfg, &path).await;
            }
            if status.is_some() {
                ipc::request(socket, "/v1/shutdown", Some(json!({}))).await?;
            }
            Ok(json!({"ok":true,"running":false}))
        }
    }
}

/// Shared by the native tray and CLI. Only the CLI reads from the terminal.
pub async fn execute(args: Vec<String>, input: Option<String>) -> Result<Value> {
    let args = Args::try_parse_from(std::iter::once("turntf-speaker".to_owned()).chain(args))?;
    dispatch(args, input).await
}

pub async fn cli() -> Result<()> {
    let mut args: Vec<_> = std::env::args().collect();
    if args.get(1).is_some_and(|arg| arg == "-v") {
        args[1] = "version".into();
    }
    let args = Args::parse_from(args);
    let input = match &args.cmd {
        Cmd::Config { op } if op == "set" => Some(std::io::read_to_string(std::io::stdin())?),
        Cmd::TestConnection { stdin: true } => Some(std::io::read_to_string(std::io::stdin())?),
        _ => None,
    };
    let text_status = !args.json && matches!(args.cmd, Cmd::Status);
    let text_test = !args.json && matches!(args.cmd, Cmd::TestConnection { .. });
    let result = dispatch(args, input).await?;
    if text_status {
        if result["running"] == true {
            println!(
                "status: RUNNING (pid={}, uptime={}s)",
                result["pid"], result["uptime_sec"]
            );
            println!(
                "turntf: connected={} logins={}",
                result["turntf"]["connected"], result["turntf"]["login_count"]
            );
            for m in result["modules"].as_array().into_iter().flatten() {
                println!(
                    "module[{}]: {} {}",
                    m["id"],
                    m["state"],
                    m["summary"].as_str().unwrap_or_default()
                );
                if let Some(rtt) = m
                    .pointer("/details/router/last_rtt_ms")
                    .and_then(Value::as_u64)
                {
                    println!("  RTT {rtt}ms");
                }
            }
        } else {
            println!("status: STOPPED");
        }
    } else if let Some(s) = result.as_str() {
        println!("{s}");
    } else if !result.is_null() {
        println!("{}", serde_json::to_string_pretty(&result)?);
    }
    if text_test && result["ok"] != true {
        bail!("all turntf endpoints failed");
    }
    Ok(())
}
