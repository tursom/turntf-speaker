package media

import (
	"testing"
	"time"
)

func TestResumeWithChangingContentItemIdentifier(t *testing.T) {
	for _, split := range []bool{false, true} {
		accum := make(mediaControlAccum)
		check := func(micros int64, line string, want int64) {
			t.Helper()
			st, ok, err := ParseMediaControlLine([]byte(line), &accum, time.UnixMicro(micros))
			if err != nil || !ok || st.PositionMs != want {
				t.Fatalf("split=%t %s: got %dms, want %dms (ok=%t err=%v)", split, line, st.PositionMs, want, ok, err)
			}
		}
		check(1797212431295919, `{"title":"Song","bundleIdentifier":"com.netease.163music","playing":false,"contentItemIdentifier":"a","durationMicros":278440045,"elapsedTimeMicros":182782517,"playbackRate":0,"timestampEpochMicros":1797212431295919}`, 182782)
		if split {
			check(1797212431750000, `{"diff":true,"payload":{"playing":true,"contentItemIdentifier":"b"}}`, 182782)
			check(1797212431950000, `{"diff":true,"payload":{"artworkMimeType":"image/jpeg"}}`, 182982)
		}
		check(1797212433069291, `{"diff":true,"payload":{"playing":true,"contentItemIdentifier":"c","timestampEpochMicros":1797212432278291,"playbackRate":1}}`, 183573)
		check(1797212434000000, `{"diff":true,"payload":{"elapsedTimeMicros":0,"contentItemIdentifier":"d"}}`, 0)
		check(1797212435000000, `{"diff":true,"payload":{"elapsedTimeMicros":50000000}}`, 50000)
		check(1797212436000000, `{"diff":true,"payload":{"title":"Next","contentItemIdentifier":"e"}}`, 0)
	}
}
