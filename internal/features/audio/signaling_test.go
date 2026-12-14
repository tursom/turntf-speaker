package audio

import (
	"testing"
	"time"
)

func TestParseAudioLanInfo(t *testing.T) {
	raw := []byte(`{
		"type": "audio_lan_info",
		"request_id": "req-1765627200",
		"lan_ips": ["192.168.1.50", "bad-ip", "192.168.1.50", "0.0.0.0", "10.0.0.8"],
		"audio_udp_port": 5000,
		"probe_udp_port": 5002,
		"timestamp_ms": 1765627200123
	}`)
	info, err := ParseAudioLanInfo(raw, 5000, 5002)
	if err != nil {
		t.Fatalf("ParseAudioLanInfo unexpected error: %v", err)
	}
	if len(info.LanIPs) != 2 || info.LanIPs[0] != "192.168.1.50" || info.LanIPs[1] != "10.0.0.8" {
		t.Fatalf("unexpected cleaned LanIPs: %v", info.LanIPs)
	}
	if info.AudioUDPPort != 5000 || info.ProbeUDPPort != 5002 {
		t.Fatalf("unexpected ports: audio=%d probe=%d", info.AudioUDPPort, info.ProbeUDPPort)
	}

	disc := NewAudioLanDiscover(time.Unix(1765627200, 0))
	if disc.Type != MsgTypeLanDiscover || disc.RequestID == "" {
		t.Fatalf("unexpected discover payload: %+v", disc)
	}
}
