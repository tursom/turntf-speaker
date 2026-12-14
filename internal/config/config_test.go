package config

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecodeSpecExample(t *testing.T) {
	const raw = `
audio:
  device: "BlackHole 2ch"
  bitrate: "96k"
  local_rtp_port: 15000
  local_rtcp_port: 15001
  relay_udp_port: 15002

media:
  enabled: true
  backend: "auto"

probe:
  interval: "2s"
  timeout: "300ms"
  direct_threshold_rtt: "80ms"
  up_success_count: 2
  down_fail_count: 3
  fallback_lan_ips:
    - "192.168.1.99"

turntf:
  base_url: "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"

peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	cfg, err := Decode(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if !cfg.Audio.IsEnabled() || cfg.Audio.Backend != "auto" || cfg.Audio.FrameDurationMs != 20 || cfg.Audio.BufferFrames != 256 {
		t.Fatalf("unexpected audio config defaults: %+v", cfg.Audio)
	}
	if !cfg.Media.IsEnabled() || cfg.Media.Backend != "auto" || cfg.Media.PollInterval.Duration != 2*time.Second {
		t.Fatalf("unexpected media config defaults: %+v", cfg.Media)
	}
	if cfg.Probe.Interval.Duration != 2*time.Second {
		t.Fatalf("unexpected probe interval: %v", cfg.Probe.Interval.Duration)
	}
	if cfg.Probe.Timeout.Duration != 300*time.Millisecond {
		t.Fatalf("unexpected probe timeout: %v", cfg.Probe.Timeout.Duration)
	}
	if cfg.Probe.DirectThresholdRTT.Duration != 80*time.Millisecond {
		t.Fatalf("unexpected direct_threshold_rtt: %v", cfg.Probe.DirectThresholdRTT.Duration)
	}
	creds, err := cfg.Turntf.Credentials.ToTurntf()
	if err != nil {
		t.Fatalf("ToTurntf() unexpected error: %v", err)
	}
	if creds.LoginName != "mac-speaker-client" || creds.Password.WireValue() != "secret-pw" {
		t.Fatalf("unexpected credentials: %+v (wire=%q)", creds, creds.Password.WireValue())
	}
}

func TestDecodeRejectsInvalidFallbackIP(t *testing.T) {
	const raw = `
probe:
  fallback_lan_ips:
    - "not-an-ip"
turntf:
  base_url:
    - "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	if _, err := Decode(strings.NewReader(raw)); err == nil {
		t.Fatalf("expected error for invalid fallback_lan_ips")
	}
}

func TestDecodeBaseURLListAndNormalization(t *testing.T) {
	const raw = `
turntf:
  base_url:
    - " https://node1.example.com/ "
    - "https://node2.example.com"
    - "https://node1.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	cfg, err := Decode(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	want := []string{"https://node1.example.com", "https://node2.example.com"}
	if len(cfg.Turntf.BaseURLs) != len(want) {
		t.Fatalf("unexpected BaseURLs length: got %v want %v", cfg.Turntf.BaseURLs, want)
	}
	for i := range want {
		if cfg.Turntf.BaseURLs[i] != want[i] {
			t.Fatalf("BaseURLs[%d] = %q, want %q", i, cfg.Turntf.BaseURLs[i], want[i])
		}
	}
}

func TestDecodeRejectsInvalidBaseURLs(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "empty list",
			yaml: "  base_url: []\n",
		},
		{
			name: "blank item",
			yaml: "  base_url:\n    - \"\"\n",
		},
		{
			name: "unsupported scheme",
			yaml: "  base_url:\n    - \"ftp://node1.example.com\"\n",
		},
		{
			name: "missing host",
			yaml: "  base_url:\n    - \"https://\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := "turntf:\n" + tc.yaml + `  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
			if _, err := Decode(strings.NewReader(raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestDecodeRejectsInvalidMediaBackend(t *testing.T) {
	const raw = `
media:
  backend: "invalid-backend"
turntf:
  base_url:
    - "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	if _, err := Decode(strings.NewReader(raw)); err == nil {
		t.Fatalf("expected error for invalid media.backend")
	}
}

func TestDecodeRejectsInvalidAudioBackendAndFrameDuration(t *testing.T) {
	const badBackend = `
audio:
  backend: "unknown"
turntf:
  base_url:
    - "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	if _, err := Decode(strings.NewReader(badBackend)); err == nil {
		t.Fatalf("expected error for invalid audio.backend")
	}

	const badFrame = `
audio:
  frame_duration_ms: 15
turntf:
  base_url:
    - "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "secret-pw"
peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"
`
	if _, err := Decode(strings.NewReader(badFrame)); err == nil {
		t.Fatalf("expected error for invalid audio.frame_duration_ms")
	}
}

func TestConfigJSONRoundTripAndSaveFile(t *testing.T) {
	cfg := Config{
		Turntf: TurntfConfig{
			BaseURLs: URLList{"https://node1.example.com/", "https://node2.example.com"},
			Credentials: CredentialsConfig{
				LoginName: "mac",
				Password:  PasswordConfig{Source: "plain", Value: "pw"},
			},
		},
		Peer: PeerConfig{
			ServerUser: UserRefConfig{NodeID: 1068, UserID: 42},
			RemoteRule: "audio",
		},
	}
	cfg.ApplyDefaults()

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(Config): %v", err)
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(Config): %v", err)
	}

	target := filepath.Join(t.TempDir(), "pc.yaml")
	savedPath, savedCfg, err := SaveFile(target, decoded)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if savedPath != target || len(savedCfg.Turntf.BaseURLs) != 2 {
		t.Fatalf("unexpected SaveFile result: path=%q urls=%v", savedPath, savedCfg.Turntf.BaseURLs)
	}

	reloaded, err := Load(target)
	if err != nil {
		t.Fatalf("Load(saved): %v", err)
	}
	if reloaded.Turntf.Credentials.Password.Value != "pw" {
		t.Fatalf("expected plain wire password preserved")
	}
	if len(reloaded.Turntf.BaseURLs) != 2 || reloaded.Turntf.BaseURLs[0] != "https://node1.example.com" {
		t.Fatalf("unexpected reloaded BaseURLs: %v", reloaded.Turntf.BaseURLs)
	}
}
