#[tauri::command]
pub async fn missing_driver() -> Result<bool, String> {
    #[cfg(windows)]
    {
        let path = std::env::var("TURNTF_SPEAKER_CONFIG")
            .ok()
            .filter(|p| !p.trim().is_empty())
            .map(|p| speaker_config::expand_path(&p))
            .unwrap_or_else(speaker_config::default_config_path);
        let config = speaker_config::Config::load_lenient(&path).map_err(|e| e.to_string())?;
        if config.audio.switch_device {
            let devices = speaker_audio::outputs(&config.audio)
                .await
                .map_err(|e| e.to_string())?;
            return Ok(!devices
                .iter()
                .any(|name| name.to_ascii_lowercase().contains("cable input")));
        }
    }
    Ok(false)
}

#[tauri::command]
pub async fn install_driver() -> Result<(), String> {
    #[cfg(windows)]
    {
        if !missing_driver().await? {
            return Ok(());
        }
        tauri::async_runtime::spawn_blocking(install)
            .await
            .map_err(|e| e.to_string())?
            .map_err(|e| format!("{e:#}"))
    }
    #[cfg(not(windows))]
    Err("VB-Cable is only available on Windows".into())
}

#[cfg(windows)]
fn install() -> anyhow::Result<()> {
    use std::{io::Write, process::Command};
    const SCRIPT: &str = include_str!("../../../scripts/install-deps.ps1");
    let mut script = tempfile::Builder::new().suffix(".ps1").tempfile()?;
    script.write_all(SCRIPT.as_bytes())?;
    let path = script.into_temp_path();
    let status = Command::new("powershell.exe")
        .args(["-NoProfile", "-ExecutionPolicy", "Bypass", "-File"])
        .arg(&path)
        .status()?;
    anyhow::ensure!(status.success(), "VB-Cable installation failed ({status})");
    Ok(())
}
