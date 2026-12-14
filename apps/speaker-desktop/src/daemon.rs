use anyhow::{bail, Result};
use serde::Deserialize;
use serde_json::Value;
use std::sync::atomic::{AtomicBool, Ordering};
use tauri::{AppHandle, Emitter, Manager};
use tokio::sync::Mutex;

#[derive(Default)]
pub struct Control {
    operation: Mutex<()>,
    quitting: AtomicBool,
}

#[derive(Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum Request {
    Status,
    Toggle,
    Stop,
    Doctor,
    Config,
    Save {
        config: Value,
    },
    Test {
        config: Value,
    },
    Module {
        id: String,
        enabled: bool,
    },
    Action {
        id: String,
        action: String,
        mode: Option<String>,
    },
}

fn token(value: &str) -> Result<&str> {
    if value.is_empty()
        || value.starts_with('-')
        || !value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
    {
        bail!("Invalid module argument");
    }
    Ok(value)
}

const IDS: [&str; 4] = [
    "/turntf/credentials/node_id",
    "/turntf/credentials/user_id",
    "/peer/server_user/node_id",
    "/peer/server_user/user_id",
];

fn config_input(mut config: Value) -> Result<String> {
    for path in IDS {
        if let Some(field) = config.pointer_mut(path) {
            if let Some(text) = field.as_str() {
                *field = Value::from(if text.is_empty() {
                    0
                } else {
                    text.parse::<i64>()?
                });
            }
        }
    }
    Ok(config.to_string())
}

async fn execute(request: Request) -> Result<Value> {
    use Request::*;
    let mut input = None;
    let args = match request {
        Status => vec!["status", "--json"],
        Toggle => vec!["toggle"],
        Stop => vec!["stop"],
        Doctor => vec!["doctor"],
        Config => vec!["config", "get"],
        Save { config } => {
            input = Some(config_input(config)?);
            vec!["config", "set"]
        }
        Test { config } => {
            input = Some(config_input(config)?);
            vec!["test-connection", "--stdin", "--json"]
        }
        Module { ref id, enabled } => vec![
            "module",
            if enabled { "enable" } else { "disable" },
            token(id)?,
        ],
        Action {
            ref id,
            ref action,
            ref mode,
        } => {
            let mut args = vec!["module"];
            if let Some(mode) = mode {
                args.extend(["--mode", token(mode)?]);
            }
            args.extend(["action", token(id)?, token(action)?]);
            args
        }
    };
    let mut reply =
        speaker_daemon::execute(args.into_iter().map(String::from).collect(), input).await?;
    if let Some(config) = reply.get_mut("config") {
        for path in IDS {
            if let Some(field) = config.pointer_mut(path) {
                if let Some(id) = field.as_i64() {
                    *field = Value::String(id.to_string());
                }
            }
        }
    }
    Ok(reply)
}

#[tauri::command]
pub async fn daemon(state: tauri::State<'_, Control>, request: Request) -> Result<Value, String> {
    let _operation = state.operation.lock().await;
    if state.quitting.load(Ordering::Acquire) {
        return Err("Shutting down".into());
    }
    execute(request).await.map_err(|e| format!("{e:#}"))
}

#[tauri::command]
pub fn quit(app: AppHandle) {
    if app.state::<Control>().quitting.swap(true, Ordering::AcqRel) {
        return;
    }
    tauri::async_runtime::spawn(async move {
        let state = app.state::<Control>();
        let _operation = state.operation.lock().await;
        // The stop command waits for output restoration, unlike an IPC acknowledgement.
        match execute(Request::Stop).await {
            Ok(_) => app.exit(0),
            Err(e) => {
                state.quitting.store(false, Ordering::Release);
                super::details(app.clone());
                let _ = app.emit_to(
                    "main",
                    "shutdown-error",
                    format!("Could not stop the daemon: {e:#}"),
                );
            }
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn draft_ids_preserve_precision_and_optional_login() {
        let draft = json!({
            "peer": {"server_user": {"user_id": "9223372036854775807"}},
            "turntf": {"credentials": {"node_id": "", "login_name": "desktop"}}
        });
        let input: Value = serde_json::from_str(&config_input(draft).unwrap()).unwrap();
        assert_eq!(input["peer"]["server_user"]["user_id"], i64::MAX);
        assert_eq!(input["turntf"]["credentials"]["node_id"], 0);
        assert_eq!(input["turntf"]["credentials"]["login_name"], "desktop");
    }

    #[test]
    fn module_tokens_cannot_be_flags_or_paths() {
        assert!(token("set_route_mode").is_ok());
        for invalid in ["", "--config", "../other", "audio/disable"] {
            assert!(token(invalid).is_err());
        }
    }
}
