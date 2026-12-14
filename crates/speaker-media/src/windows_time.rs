use speaker_protocol::MediaState;

const TICKS_PER_MS: i64 = 10_000;
const UNIX_EPOCH_MS: i64 = 11_644_473_600_000;

pub fn seek_ticks(ms: i64) -> Option<i64> {
    ms.checked_mul(TICKS_PER_MS).filter(|v| *v >= 0)
}

pub fn timeline(state: &mut MediaState, position: i64, end: i64, updated: i64) {
    state.position_ms = position.max(0) / TICKS_PER_MS;
    state.duration_ms = end.max(0) / TICKS_PER_MS;
    // WinRT DateTime counts 100ns ticks since January 1601.
    let updated_ms = updated / TICKS_PER_MS - UNIX_EPOCH_MS;
    if (0..86_400_000).contains(&(state.timestamp_ms - updated_ms)) {
        state.timestamp_ms = updated_ms;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn seek_and_timeline_units() {
        let mut s = crate::active(true, 1.5);
        let now = s.timestamp_ms;
        let anchor = (now - 1000 + UNIX_EPOCH_MS) * TICKS_PER_MS;
        timeline(&mut s, 120_000_000, 600_000_000, anchor);
        s.extrapolate(now);
        assert_eq!((s.position_ms, s.duration_ms), (13500, 60000));
        assert_eq!(seek_ticks(13500), Some(135_000_000));
        assert_eq!(seek_ticks(i64::MAX), None);
        assert_eq!(seek_ticks(-1), None);
        timeline(&mut s, -1, 0, 0);
        assert_eq!((s.position_ms, s.timestamp_ms), (0, now));
    }
}
