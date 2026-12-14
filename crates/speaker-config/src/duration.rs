//! Go time.Duration strings on output, also accepting integer nanoseconds from JSON.
use serde::{Deserialize, Deserializer, Serializer};
use std::time::Duration;

pub fn serialize<S: Serializer>(d: &Duration, serializer: S) -> Result<S::Ok, S::Error> {
    let seconds = d.as_secs();
    let text = if seconds < 60 {
        format!("{d:?}")
    } else {
        let hours = seconds / 3600;
        let minutes = seconds / 60 % 60;
        let remainder = *d - Duration::from_secs(seconds - seconds % 60);
        let prefix = if hours > 0 {
            format!("{hours}h")
        } else {
            String::new()
        };
        let fraction = format!("{:09}", remainder.subsec_nanos());
        let fraction = fraction.trim_end_matches('0');
        let dot = if fraction.is_empty() { "" } else { "." };
        format!("{prefix}{minutes}m{}{dot}{fraction}s", remainder.as_secs())
    };
    serializer.serialize_str(&text)
}

pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<Duration, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Input {
        Text(String),
        Nanos(u64),
    }
    let ns = match Input::deserialize(d)? {
        Input::Text(text) => parse(text.trim()),
        Input::Nanos(ns) => Some(ns),
    };
    ns.filter(|&ns| ns <= i64::MAX as u64)
        .map(Duration::from_nanos)
        .ok_or_else(|| serde::de::Error::custom("invalid duration (expected e.g. 2s or 300ms)"))
}

fn parse(mut text: &str) -> Option<u64> {
    if matches!(text, "" | "0" | "+0" | "-0") {
        return Some(0);
    }
    text = text.strip_prefix('+').unwrap_or(text);
    let mut total = 0u64;
    loop {
        let number = text.trim_start_matches(|c: char| c.is_ascii_digit() || c == '.');
        let value = &text[..text.len() - number.len()];
        let (whole, fraction) = value.split_once('.').unwrap_or((value, ""));
        if (whole.is_empty() && fraction.is_empty()) || fraction.contains('.') {
            return None;
        }
        let whole = if whole.is_empty() {
            0
        } else {
            whole.parse::<u64>().ok()?
        };
        text = number.trim_start_matches(|c: char| c.is_alphabetic());
        let scale = match &number[..number.len() - text.len()] {
            "h" => 3_600_000_000_000,
            "m" => 60_000_000_000,
            "s" => 1_000_000_000,
            "ms" => 1_000_000,
            "us" | "µs" | "μs" => 1_000,
            "ns" => 1,
            _ => return None,
        };
        total = total.checked_add(whole.checked_mul(scale)?)?;
        if !fraction.is_empty() {
            let digits = &fraction[..fraction.len().min(19)];
            let nanos =
                digits.parse::<u128>().ok()? * scale as u128 / 10u128.pow(digits.len() as u32);
            total = total.checked_add(nanos as u64)?;
        }
        if text.is_empty() {
            return Some(total);
        }
    }
}
