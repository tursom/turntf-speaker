package audio

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

const (
	MsgTypeLanDiscover = "audio_lan_discover"
	MsgTypeLanInfo     = "audio_lan_info"
)

type AudioLanDiscover struct {
	Type        string `json:"type"`
	RequestID   string `json:"request_id"`
	SourceIP    string `json:"source_ip"`
	TimestampMs int64  `json:"timestamp_ms"`
}

func NewAudioLanDiscover(now time.Time) AudioLanDiscover {
	if now.IsZero() {
		now = time.Now()
	}
	return AudioLanDiscover{
		Type:        MsgTypeLanDiscover,
		RequestID:   fmt.Sprintf("req-%d", now.UnixNano()),
		TimestampMs: now.UnixMilli(),
	}
}

type AudioLanInfo struct {
	Type         string   `json:"type"`
	RequestID    string   `json:"request_id"`
	LanIPs       []string `json:"lan_ips"`
	AudioUDPPort int      `json:"audio_udp_port"`
	ProbeUDPPort int      `json:"probe_udp_port"`
	TimestampMs  int64    `json:"timestamp_ms"`
}

// ParseAudioLanInfo parses and validates an incoming audio_lan_info JSON packet.
// Invalid/duplicate IPs are filtered while preserving order.
func ParseAudioLanInfo(raw []byte, defaultAudioPort, defaultProbePort int) (AudioLanInfo, error) {
	var info AudioLanInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return AudioLanInfo{}, fmt.Errorf("decode audio_lan_info: %w", err)
	}
	if info.Type != MsgTypeLanInfo {
		return AudioLanInfo{}, fmt.Errorf("unexpected message type %q", info.Type)
	}
	if info.AudioUDPPort == 0 {
		info.AudioUDPPort = defaultAudioPort
	}
	if info.ProbeUDPPort == 0 {
		info.ProbeUDPPort = defaultProbePort
	}
	if info.AudioUDPPort <= 0 || info.AudioUDPPort > 65535 {
		return AudioLanInfo{}, fmt.Errorf("invalid audio_udp_port %d", info.AudioUDPPort)
	}
	if info.ProbeUDPPort <= 0 || info.ProbeUDPPort > 65535 {
		return AudioLanInfo{}, fmt.Errorf("invalid probe_udp_port %d", info.ProbeUDPPort)
	}

	seen := make(map[string]struct{}, len(info.LanIPs))
	cleaned := make([]string, 0, len(info.LanIPs))
	for _, rawIP := range info.LanIPs {
		addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
		if err != nil {
			continue
		}
		addr = addr.Unmap()
		if addr.IsUnspecified() || addr.IsMulticast() {
			continue
		}
		norm := addr.String()
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		cleaned = append(cleaned, norm)
	}
	info.LanIPs = cleaned
	if len(info.LanIPs) == 0 && len(raw) == 0 {
		return AudioLanInfo{}, errors.New("empty audio_lan_info payload")
	}
	return info, nil
}
