use anyhow::{ensure, Context, Result};
use std::{fs, io::ErrorKind, path::Path};

const SAVED: &str = "saved-audio-device.txt";
const TARGET: &str = "virtual-audio-device.txt";

pub(crate) trait Switcher {
    fn current(&self) -> Result<String>;
    fn outputs(&self) -> Result<Vec<String>>;
    fn set(&self, name: &str) -> Result<()>;
    fn ensure(&self, _dir: &Path, name: &str) -> Result<()> {
        ensure!(
            self.outputs()?.iter().any(|d| d == name),
            "audio output not found: {name}"
        );
        Ok(())
    }
    fn cleanup(&self, _dir: &Path, _name: &str) -> Result<()> {
        Ok(())
    }
}

pub(crate) fn save(path: &Path, value: &str) -> Result<()> {
    let temp = path.with_extension("tmp");
    fs::write(&temp, format!("{value}\n"))?;
    fs::rename(temp, path)?;
    Ok(())
}

pub(crate) fn read(path: &Path) -> Result<Option<String>> {
    match fs::read_to_string(path) {
        Ok(s) => Ok(Some(s.trim().to_owned())),
        Err(e) if e.kind() == ErrorKind::NotFound => Ok(None),
        Err(e) => Err(e.into()),
    }
}

pub(crate) fn switch(dev: &dyn Switcher, dir: &Path, target: &str) -> Result<()> {
    ensure!(!dir.as_os_str().is_empty(), "missing audio state directory");
    ensure!(!target.is_empty(), "missing virtual audio device");
    restore(dev, dir, target)?;
    let original = dev.current()?;
    ensure!(!original.is_empty(), "empty default audio device");
    if target == original {
        return Ok(());
    }
    fs::create_dir_all(dir)?;
    save(&dir.join(TARGET), target)?;
    save(&dir.join(SAVED), &original)?;
    dev.ensure(dir, target)?;
    dev.set(target)
        .with_context(|| format!("switch output to {target}"))
}

pub(crate) fn restore(dev: &dyn Switcher, dir: &Path, configured: &str) -> Result<()> {
    if dir.as_os_str().is_empty() {
        return Ok(());
    }
    let target = read(&dir.join(TARGET))?.unwrap_or_else(|| configured.to_owned());
    if let Some(saved) = read(&dir.join(SAVED))? {
        // Don't undo a manual output change during capture or after a crash.
        if dev.current()? == target {
            let outputs = dev.outputs()?;
            let available = |s: &&String| !s.is_empty() && **s != target;
            let fallback = || {
                outputs.iter().filter(available).min_by_key(|name| {
                    let name = name.to_lowercase();
                    !["built-in", "speakers", "internal", "macbook", "扬声器"]
                        .iter()
                        .any(|s| name.contains(s))
                })
            };
            let dest = outputs
                .iter()
                .filter(available)
                .find(|s| **s == saved)
                .or_else(fallback)
                .context("no audio output available for restore")?;
            dev.set(dest)
                .with_context(|| format!("restore output {dest}"))?;
        }
        fs::remove_file(dir.join(SAVED))?;
    }
    dev.cleanup(dir, &target)?;
    if dir.join(TARGET).exists() {
        fs::remove_file(dir.join(TARGET))?;
    }
    Ok(())
}

#[cfg(unix)]
pub(crate) fn command(bin: &str, args: &[&str]) -> Result<String> {
    let out = std::process::Command::new(bin)
        .args(args)
        .output()
        .with_context(|| format!("run {bin}"))?;
    ensure!(
        out.status.success(),
        "{bin} {args:?}: {}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr).trim()
    );
    Ok(String::from_utf8(out.stdout)?.trim().to_owned())
}
