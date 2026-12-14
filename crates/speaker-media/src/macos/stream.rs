use super::{active, artwork, MediaState};
use base64::{
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD},
    Engine,
};
use serde_json::{Map, Value};

type Fields = Map<String, Value>;

#[derive(Default)]
pub(super) struct Accumulator {
    fields: Fields,
    cover: Option<artwork::Artwork>,
    anchor: i64,
    previous: Option<MediaState>,
}

fn text<'a>(fields: &'a Fields, key: &str) -> &'a str {
    fields
        .get(key)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .trim()
}

fn millis(fields: &Fields, micros: &str, seconds: &str) -> Option<i64> {
    fields
        .get(micros)
        .and_then(Value::as_i64)
        .filter(|v| *v >= 0)
        .map(|us| us / 1000)
        .or_else(|| {
            fields
                .get(seconds)?
                .as_f64()
                .filter(|v| *v >= 0.0)
                .map(|s| (s * 1000.).round() as i64)
        })
}

fn timestamp(fields: &Fields, now: i64) -> Option<i64> {
    fields
        .get("timestampEpochMicros")
        .and_then(Value::as_f64)
        .map(|us| (us / 1000.) as i64)
        .or_else(|| {
            let ts = text(fields, "timestamp");
            chrono::DateTime::parse_from_rfc3339(ts)
                .or_else(|_| chrono::DateTime::parse_from_str(ts, "%Y-%m-%dT%H:%M:%S%z"))
                .ok()
                .map(|ts| ts.timestamp_millis())
        })
        .filter(|ts| *ts > 0 && *ts <= now && now - *ts <= 86_400_000)
}

fn friendly(bundle: &str) -> &str {
    match bundle {
        "com.spotify.client" => "Spotify",
        "com.apple.QuickTimePlayerX" => "QuickTime Player",
        "org.mozilla.firefox" => "Firefox",
        "com.brave.Browser" => "Brave",
        "com.microsoft.edgemac" => "Edge",
        "com.colliderli.iina" => "IINA",
        "org.videolan.vlc" => "VLC",
        "com.netease.163music" => "NetEaseMusic",
        "com.tencent.QQMusicMac" => "QQMusic",
        _ => bundle.rsplit('.').next().unwrap_or_default(),
    }
}

impl Accumulator {
    pub(super) fn update(&mut self, line: &str, now: i64) -> Option<MediaState> {
        let mut event: Fields = serde_json::from_str(line).ok()?;
        if !matches!(text(&event, "type"), "" | "data") {
            return None;
        }
        let diff = event.get("diff") == Some(&Value::Bool(true));
        let mut update = match event.remove("payload") {
            Some(Value::Null) => {
                *self = Self::default();
                return Some(MediaState::stopped());
            }
            Some(Value::Object(fields)) => fields,
            Some(_) => return None,
            None => event,
        };
        if !diff {
            *self = Self::default();
        }
        let old = &mut self.fields;
        let changed = |key: &str| update.contains_key(key) && old.get(key) != update.get(key);
        // Some players regenerate the content ID on resume even for the same track.
        let track = changed("title")
            || changed("bundleIdentifier")
            || changed("uniqueIdentifier")
            || (text(old, "title").is_empty() && changed("contentItemIdentifier"))
            || ["duration", "durationMicros"].iter().any(|k| {
                changed(k) && old.get(*k).and_then(Value::as_f64).unwrap_or_default() > 0.
            });
        let elapsed = [
            "elapsedTimeMicros",
            "elapsedTime",
            "elapsedTimeNowMicros",
            "elapsedTimeNow",
        ];
        let position = elapsed.iter().any(|k| update.contains_key(*k));
        let status = ["playing", "playbackState", "state"];
        let playback = status.iter().any(|k| update.contains_key(*k));
        // A rate or pause event may lack a new base position. Freeze the old
        // clock at the transition before switching rates and re-anchoring.
        let transition = playback || update.contains_key("playbackRate");
        let ts = timestamp(&update, now);
        if !track && !position && transition && ts.is_none() {
            if let Some(previous) = self.previous.as_mut() {
                previous.extrapolate(now);
                old.insert(
                    "elapsedTimeMicros".into(),
                    Value::from(previous.position_ms.saturating_mul(1000)),
                );
            }
        }
        if track || position {
            for k in elapsed {
                old.remove(k);
            }
        }
        if track {
            self.cover = None;
        }
        if playback {
            for k in status {
                old.remove(k);
            }
        }
        if update.contains_key("durationMicros") || update.contains_key("duration") {
            old.remove("durationMicros");
            old.remove("duration");
        }
        if let Some(ts) = ts {
            self.anchor = ts;
        } else if track || position || transition || self.anchor == 0 {
            self.anchor = now;
        }
        if let Some(raw) = update.remove("artworkData") {
            self.cover = raw
                .as_str()
                .map(str::trim)
                .filter(|s| s.len() <= artwork::MAX_INPUT.div_ceil(3) * 4)
                .and_then(|s| {
                    STANDARD
                        .decode(s)
                        .or_else(|_| STANDARD_NO_PAD.decode(s))
                        .ok()
                })
                .and_then(|bytes| artwork::process(&bytes).ok());
        }
        for (k, v) in update {
            if v.is_null() {
                old.remove(&k);
            } else {
                old.insert(k, v);
            }
        }
        let bundle = text(old, "bundleIdentifier");
        let title = text(old, "title");
        self.previous = None;
        let playing = match old.get("playing").and_then(Value::as_bool) {
            Some(v) => v,
            None => match text(old, "playbackState").to_ascii_lowercase().as_str() {
                "playing" => true,
                "paused" => false,
                "" => match text(old, "state").to_ascii_lowercase().as_str() {
                    "playing" => true,
                    "paused" => false,
                    "" if !title.is_empty() || !bundle.is_empty() => false,
                    _ => return Some(MediaState::stopped()),
                },
                _ => return Some(MediaState::stopped()),
            },
        };
        let mut state = active(
            playing,
            old.get("playbackRate")
                .and_then(Value::as_f64)
                .unwrap_or(1.0),
        );
        state.title = title.into();
        state.app = match text(old, "app") {
            "" => friendly(bundle),
            app => app,
        }
        .into();
        state.artist = text(old, "artist").into();
        state.album = text(old, "album").into();
        state.duration_ms = millis(old, "durationMicros", "duration").unwrap_or_default();
        state.position_ms = millis(old, "elapsedTimeMicros", "elapsedTime")
            .or_else(|| millis(old, "elapsedTimeNowMicros", "elapsedTimeNow"))
            .unwrap_or_default();
        state.timestamp_ms = self.anchor;
        state.extrapolate(now);
        state.timestamp_ms = now;
        self.previous = Some(state.clone());
        if let Some(art) = &self.cover {
            art.attach(&mut state);
        }
        Some(state)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn rate_and_pause_diffs_keep_progress() {
        let mut a = Accumulator::default();
        a.update(r#"{"playing":true,"elapsedTime":10}"#, 1000)
            .unwrap();
        let fast = a
            .update(r#"{"diff":true,"payload":{"playbackRate":2}}"#, 3000)
            .unwrap();
        assert_eq!(fast.position_ms, 12000);
        let paused = a
            .update(r#"{"diff":true,"payload":{"playing":false}}"#, 5000)
            .unwrap();
        assert_eq!(paused.position_ms, 16000);
        assert_eq!(paused.playback_rate, 0.0);
    }
    #[test]
    fn split_resume_does_not_rewind_on_artwork_or_id_change() {
        let mut a = Accumulator::default();
        let now = 1797212431295;
        let s = a.update(r#"{"title":"Song","bundleIdentifier":"com.netease.163music","playing":false,"contentItemIdentifier":"a","durationMicros":278440045,"elapsedTimeMicros":182782517,"playbackRate":0}"#, now).unwrap();
        assert_eq!(s.app, "NetEaseMusic");
        assert_eq!(s.duration_ms, 278440);
        let mut check =
            |line, time, expected| assert_eq!(a.update(line, time).unwrap().position_ms, expected);
        check(
            r#"{"diff":true,"payload":{"playing":true,"contentItemIdentifier":"b"}}"#,
            now + 500,
            182782,
        );
        check(
            r#"{"diff":true,"payload":{"artworkMimeType":"image/jpeg"}}"#,
            now + 700,
            182982,
        );
        check(
            r#"{"diff":true,"payload":{"playing":true,"contentItemIdentifier":"c","timestampEpochMicros":1797212432278291,"playbackRate":1}}"#,
            1797212433069,
            183573,
        );
        check(
            r#"{"diff":true,"payload":{"elapsedTime":50.25}}"#,
            now + 2000,
            50250,
        );
        check(r#"{"diff":true,"payload":{"title":"Next"}}"#, now + 3000, 0);
        assert!(
            !a.update(r#"{"type":"data","payload":null}"#, now)
                .unwrap()
                .active
        );
        assert!(a
            .update(r#"{"type":"error","payload":null}"#, now)
            .is_none());
    }
}
