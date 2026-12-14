package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	turntf "github.com/tursom/turntf-go"
	"gopkg.in/yaml.v3"
)

const (
	DefaultConfigRelPath     = ".config/turntf-speaker/pc.yaml"
	DefaultStateRelDir       = ".local/state/turntf-speaker"
	DefaultAudioDevice       = "BlackHole 2ch"
	DefaultAudioBackend      = "auto"
	DefaultAudioBitrate      = "96k"
	DefaultAudioFrameDurMs   = 20
	DefaultAudioBufferFrames = 256
	DefaultLocalRTPPort      = 15000
	DefaultLocalRTCPPort     = 15001
	DefaultRelayUDPPort      = 15002
	DefaultMobileAudioPort   = 5000
	DefaultMobileProbePort   = 5002
	DefaultProbeInterval     = 2 * time.Second
	DefaultProbeTimeout      = 300 * time.Millisecond
	DefaultDirectRTT         = 80 * time.Millisecond
	DefaultUpSuccessCount    = 2
	DefaultDownFailCount     = 3
	DefaultRequestTimeout    = 10 * time.Second
	DefaultPingInterval      = 10 * time.Second
	DefaultHandshakeTimeout  = 10 * time.Second
	DefaultUDPIdleTimeout    = 2 * time.Minute
	DefaultRemoteRule        = "audio"
	DefaultDiscoveryInterval = 30 * time.Second
	DefaultMediaBackend      = "auto"
	DefaultMediaPollInterval = 2 * time.Second
)

// Duration wraps time.Duration with human-readable YAML string decoding/encoding.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("duration must be a scalar")
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(node.Value))
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			d.Duration = 0
			return nil
		}
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		d.Duration = parsed
		return nil
	}
	var ns int64
	if err := json.Unmarshal(data, &ns); err == nil {
		d.Duration = time.Duration(ns)
		return nil
	}
	return errors.New("duration must be a string (e.g. \"2s\") or integer nanoseconds")
}

// Config is the root configuration for turntf-speaker.
// Top-level sections mirror pc-side-spec.md while leaving daemon/modules extensible.
type Config struct {
	Audio   AudioConfig    `yaml:"audio" json:"audio"`
	Media   MediaConfig    `yaml:"media" json:"media"`
	Probe   ProbeConfig    `yaml:"probe" json:"probe"`
	Turntf  TurntfConfig   `yaml:"turntf" json:"turntf"`
	Peer    PeerConfig     `yaml:"peer" json:"peer"`
	Daemon  DaemonConfig   `yaml:"daemon" json:"daemon"`
	Modules map[string]any `yaml:"modules,omitempty" json:"modules,omitempty"`
}

type MediaConfig struct {
	Enabled          *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Backend          string   `yaml:"backend,omitempty" json:"backend,omitempty"`
	MediaControlPath string   `yaml:"media_control_path,omitempty" json:"media_control_path,omitempty"`
	PollInterval     Duration `yaml:"poll_interval,omitempty" json:"poll_interval,omitempty"`
}

func (m MediaConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

type AudioConfig struct {
	Enabled         *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Backend         string `yaml:"backend,omitempty" json:"backend,omitempty"`
	Device          string `yaml:"device" json:"device"`
	Bitrate         string `yaml:"bitrate" json:"bitrate"`
	FrameDurationMs int    `yaml:"frame_duration_ms,omitempty" json:"frame_duration_ms,omitempty"`
	BufferFrames    int    `yaml:"buffer_frames,omitempty" json:"buffer_frames,omitempty"`
	LocalRTPPort    int    `yaml:"local_rtp_port" json:"local_rtp_port"`
	LocalRTCPPort   int    `yaml:"local_rtcp_port" json:"local_rtcp_port"`
	RelayUDPPort    int    `yaml:"relay_udp_port" json:"relay_udp_port"`
	FFmpegPath      string `yaml:"ffmpeg_path,omitempty" json:"ffmpeg_path,omitempty"`
	SwitchPath      string `yaml:"switch_audio_source_path,omitempty" json:"switch_audio_source_path,omitempty"`
}

func (a AudioConfig) IsEnabled() bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

type ProbeConfig struct {
	Interval           Duration `yaml:"interval" json:"interval"`
	Timeout            Duration `yaml:"timeout" json:"timeout"`
	DirectThresholdRTT Duration `yaml:"direct_threshold_rtt" json:"direct_threshold_rtt"`
	UpSuccessCount     int      `yaml:"up_success_count" json:"up_success_count"`
	DownFailCount      int      `yaml:"down_fail_count" json:"down_fail_count"`
	FallbackLANIPs     []string `yaml:"fallback_lan_ips" json:"fallback_lan_ips"`
	DefaultAudioPort   int      `yaml:"default_audio_port,omitempty" json:"default_audio_port,omitempty"`
	DefaultProbePort   int      `yaml:"default_probe_port,omitempty" json:"default_probe_port,omitempty"`
}

// URLList decodes either a YAML sequence of URLs or a single scalar URL string
// (for backward compatibility), and always encodes as a YAML sequence.
type URLList []string

func (u *URLList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.SequenceNode:
		var items []string
		if err := node.Decode(&items); err != nil {
			return err
		}
		*u = URLList(items)
		return nil
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			*u = nil
			return nil
		}
		var single string
		if err := node.Decode(&single); err != nil {
			return err
		}
		if strings.TrimSpace(single) == "" {
			*u = nil
			return nil
		}
		*u = URLList{single}
		return nil
	default:
		return errors.New("turntf.base_url must be a list of URLs or a single URL string")
	}
}

func (u URLList) MarshalYAML() (any, error) {
	return []string(u), nil
}

type TurntfConfig struct {
	BaseURLs       URLList           `yaml:"base_url" json:"base_url"`
	Credentials    CredentialsConfig `yaml:"credentials" json:"credentials"`
	RequestTimeout Duration          `yaml:"request_timeout,omitempty" json:"request_timeout,omitempty"`
	PingInterval   Duration          `yaml:"ping_interval,omitempty" json:"ping_interval,omitempty"`
}

type CredentialsConfig struct {
	NodeID    int64          `yaml:"node_id,omitempty" json:"node_id,omitempty"`
	UserID    int64          `yaml:"user_id,omitempty" json:"user_id,omitempty"`
	LoginName string         `yaml:"login_name,omitempty" json:"login_name,omitempty"`
	Password  PasswordConfig `yaml:"password" json:"password"`
}

func (c CredentialsConfig) ToTurntf() (turntf.Credentials, error) {
	var pw turntf.PasswordInput
	switch strings.ToLower(strings.TrimSpace(c.Password.Source)) {
	case "", "plain", "hashed":
		if strings.TrimSpace(c.Password.Value) == "" {
			return turntf.Credentials{}, errors.New("password is required")
		}
		// turntf authenticates the wire value as plaintext. HashedPassword is used
		// here to pass the configured password verbatim without client-side bcrypt hashing.
		pw = turntf.HashedPassword(c.Password.Value)
	default:
		return turntf.Credentials{}, fmt.Errorf("unsupported password source %q", c.Password.Source)
	}
	return turntf.Credentials{
		NodeID:    c.NodeID,
		UserID:    c.UserID,
		LoginName: strings.TrimSpace(c.LoginName),
		Password:  pw,
	}, nil
}

type PasswordConfig struct {
	Source string `yaml:"source" json:"source"`
	Value  string `yaml:"value" json:"value"`
}

type UserRefConfig struct {
	NodeID int64 `yaml:"node_id" json:"node_id"`
	UserID int64 `yaml:"user_id" json:"user_id"`
}

func (u UserRefConfig) ToTurntf() turntf.UserRef {
	return turntf.UserRef{NodeID: u.NodeID, UserID: u.UserID}
}

type PeerConfig struct {
	ServerUser       UserRefConfig `yaml:"server_user" json:"server_user"`
	RemoteRule       string        `yaml:"remote_rule" json:"remote_rule"`
	HandshakeTimeout Duration      `yaml:"handshake_timeout,omitempty" json:"handshake_timeout,omitempty"`
	UDPIdleTimeout   Duration      `yaml:"udp_idle_timeout,omitempty" json:"udp_idle_timeout,omitempty"`
}

type DaemonConfig struct {
	StateDir   string `yaml:"state_dir,omitempty" json:"state_dir,omitempty"`
	SocketPath string `yaml:"socket_path,omitempty" json:"socket_path,omitempty"`
	PIDFile    string `yaml:"pid_file,omitempty" json:"pid_file,omitempty"`
	LogFile    string `yaml:"log_file,omitempty" json:"log_file,omitempty"`
}

// DefaultConfigPath returns ~/.config/turntf-speaker/pc.yaml.
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, DefaultConfigRelPath), nil
}

// DefaultStateDir returns ~/.local/state/turntf-speaker.
func DefaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "turntf-speaker")
	}
	return filepath.Join(home, DefaultStateRelDir)
}

func ExpandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// Load reads, applies defaults, and validates a YAML config file.
func Load(path string) (Config, error) {
	resolved := ExpandPath(path)
	if resolved == "" {
		var err error
		resolved, err = DefaultConfigPath()
		if err != nil {
			return Config{}, err
		}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return Config{}, fmt.Errorf("open config %s: %w", resolved, err)
	}
	defer f.Close()
	return Decode(f)
}

// Decode parses YAML into Config with strict unknown-field checking, defaults, and validation.
func Decode(r io.Reader) (Config, error) {
	cfg, valErr, parseErr := decodeLenient(r)
	if parseErr != nil {
		return Config{}, parseErr
	}
	if valErr != nil {
		return Config{}, valErr
	}
	return cfg, nil
}

// LoadLenient reads a YAML config file, applies defaults, and returns both the decoded Config
// and any validation error separately so UI editors can inspect and fix invalid files.
func LoadLenient(path string) (cfg Config, exists bool, valErr error, err error) {
	resolved := ExpandPath(path)
	if resolved == "" {
		resolved, err = DefaultConfigPath()
		if err != nil {
			return Config{}, false, nil, err
		}
	}
	f, openErr := os.Open(resolved)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			var def Config
			def.ApplyDefaults()
			return def, false, def.Validate(), nil
		}
		return Config{}, false, nil, fmt.Errorf("open config %s: %w", resolved, openErr)
	}
	defer f.Close()
	cfg, valErr, parseErr := decodeLenient(f)
	if parseErr != nil {
		return Config{}, true, nil, parseErr
	}
	return cfg, true, valErr, nil
}

// SaveFile validates cfg, marshals it as YAML, and writes it atomically with 0600 permissions.
func SaveFile(path string, cfg Config) (string, Config, error) {
	resolved := ExpandPath(path)
	if resolved == "" {
		var err error
		resolved, err = DefaultConfigPath()
		if err != nil {
			return "", Config{}, err
		}
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return "", Config{}, err
	}

	// Keep daemon socket/pid/log omitted in YAML when they equal defaults derived from state_dir.
	toWrite := cfg
	if toWrite.Daemon.StateDir != "" {
		if toWrite.Daemon.SocketPath == filepath.Join(toWrite.Daemon.StateDir, "turntf-speaker.sock") {
			toWrite.Daemon.SocketPath = ""
		}
		if toWrite.Daemon.PIDFile == filepath.Join(toWrite.Daemon.StateDir, "turntf-speaker.pid") {
			toWrite.Daemon.PIDFile = ""
		}
		if toWrite.Daemon.LogFile == filepath.Join(toWrite.Daemon.StateDir, "turntf-speaker.log") {
			toWrite.Daemon.LogFile = ""
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(toWrite); err != nil {
		return "", Config{}, err
	}
	_ = enc.Close()

	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", Config{}, err
	}
	tmp, err := os.CreateTemp(dir, ".pc.yaml.tmp-*")
	if err != nil {
		return "", Config{}, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		cleanupTmp()
		return "", Config{}, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return "", Config{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", Config{}, err
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		_ = os.Remove(tmpPath)
		return "", Config{}, err
	}
	return resolved, cfg, nil
}

func decodeLenient(r io.Reader) (cfg Config, valErr error, parseErr error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Config{}, nil, err
		}
		return Config{}, nil, errors.New("config must contain exactly one YAML document")
	}
	cfg.ApplyDefaults()
	return cfg, cfg.Validate(), nil
}

func (c *Config) ApplyDefaults() {
	if strings.TrimSpace(c.Audio.Backend) == "" {
		c.Audio.Backend = DefaultAudioBackend
	} else {
		c.Audio.Backend = strings.ToLower(strings.TrimSpace(c.Audio.Backend))
	}
	if strings.TrimSpace(c.Audio.Device) == "" {
		c.Audio.Device = DefaultAudioDevice
	}
	if strings.TrimSpace(c.Audio.Bitrate) == "" {
		c.Audio.Bitrate = DefaultAudioBitrate
	}
	if c.Audio.FrameDurationMs == 0 {
		c.Audio.FrameDurationMs = DefaultAudioFrameDurMs
	}
	if c.Audio.BufferFrames == 0 {
		c.Audio.BufferFrames = DefaultAudioBufferFrames
	}
	if c.Audio.LocalRTPPort == 0 {
		c.Audio.LocalRTPPort = DefaultLocalRTPPort
	}
	if c.Audio.LocalRTCPPort == 0 {
		c.Audio.LocalRTCPPort = DefaultLocalRTCPPort
	}
	if c.Audio.RelayUDPPort == 0 {
		c.Audio.RelayUDPPort = DefaultRelayUDPPort
	}

	if strings.TrimSpace(c.Media.Backend) == "" {
		c.Media.Backend = DefaultMediaBackend
	} else {
		c.Media.Backend = strings.ToLower(strings.TrimSpace(c.Media.Backend))
	}
	if c.Media.PollInterval.Duration == 0 {
		c.Media.PollInterval.Duration = DefaultMediaPollInterval
	}

	if c.Probe.Interval.Duration == 0 {
		c.Probe.Interval.Duration = DefaultProbeInterval
	}
	if c.Probe.Timeout.Duration == 0 {
		c.Probe.Timeout.Duration = DefaultProbeTimeout
	}
	if c.Probe.DirectThresholdRTT.Duration == 0 {
		c.Probe.DirectThresholdRTT.Duration = DefaultDirectRTT
	}
	if c.Probe.UpSuccessCount == 0 {
		c.Probe.UpSuccessCount = DefaultUpSuccessCount
	}
	if c.Probe.DownFailCount == 0 {
		c.Probe.DownFailCount = DefaultDownFailCount
	}
	if c.Probe.DefaultAudioPort == 0 {
		c.Probe.DefaultAudioPort = DefaultMobileAudioPort
	}
	if c.Probe.DefaultProbePort == 0 {
		c.Probe.DefaultProbePort = DefaultMobileProbePort
	}

	if len(c.Turntf.BaseURLs) > 0 {
		seen := make(map[string]struct{}, len(c.Turntf.BaseURLs))
		normalized := make(URLList, 0, len(c.Turntf.BaseURLs))
		for _, raw := range c.Turntf.BaseURLs {
			trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
			if trimmed == "" {
				normalized = append(normalized, "")
				continue
			}
			if _, dup := seen[trimmed]; dup {
				continue
			}
			seen[trimmed] = struct{}{}
			normalized = append(normalized, trimmed)
		}
		c.Turntf.BaseURLs = normalized
	}
	if c.Turntf.RequestTimeout.Duration == 0 {
		c.Turntf.RequestTimeout.Duration = DefaultRequestTimeout
	}
	if c.Turntf.PingInterval.Duration == 0 {
		c.Turntf.PingInterval.Duration = DefaultPingInterval
	}

	if strings.TrimSpace(c.Peer.RemoteRule) == "" {
		c.Peer.RemoteRule = DefaultRemoteRule
	}
	if c.Peer.HandshakeTimeout.Duration == 0 {
		c.Peer.HandshakeTimeout.Duration = DefaultHandshakeTimeout
	}
	if c.Peer.UDPIdleTimeout.Duration == 0 {
		c.Peer.UDPIdleTimeout.Duration = DefaultUDPIdleTimeout
	}

	c.Daemon.StateDir = ExpandPath(c.Daemon.StateDir)
	if c.Daemon.StateDir == "" {
		c.Daemon.StateDir = DefaultStateDir()
	}
	c.Daemon.SocketPath = ExpandPath(c.Daemon.SocketPath)
	if c.Daemon.SocketPath == "" {
		c.Daemon.SocketPath = filepath.Join(c.Daemon.StateDir, "turntf-speaker.sock")
	}
	c.Daemon.PIDFile = ExpandPath(c.Daemon.PIDFile)
	if c.Daemon.PIDFile == "" {
		c.Daemon.PIDFile = filepath.Join(c.Daemon.StateDir, "turntf-speaker.pid")
	}
	c.Daemon.LogFile = ExpandPath(c.Daemon.LogFile)
	if c.Daemon.LogFile == "" {
		c.Daemon.LogFile = filepath.Join(c.Daemon.StateDir, "turntf-speaker.log")
	}
}

func (c Config) Validate() error {
	if len(c.Turntf.BaseURLs) == 0 {
		return errors.New("turntf.base_url is required")
	}
	for i, rawURL := range c.Turntf.BaseURLs {
		if strings.TrimSpace(rawURL) == "" {
			return fmt.Errorf("turntf.base_url[%d] must be non-empty", i)
		}
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return fmt.Errorf("invalid turntf.base_url[%d] %q: %w", i, rawURL, err)
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https", "ws", "wss":
		default:
			return fmt.Errorf("invalid turntf.base_url[%d] %q: unsupported scheme %q", i, rawURL, parsed.Scheme)
		}
		if strings.TrimSpace(parsed.Host) == "" {
			return fmt.Errorf("invalid turntf.base_url[%d] %q: host is required", i, rawURL)
		}
	}
	hasLoginName := strings.TrimSpace(c.Turntf.Credentials.LoginName) != ""
	hasUserIDs := c.Turntf.Credentials.NodeID > 0 && c.Turntf.Credentials.UserID > 0
	if !hasLoginName && !hasUserIDs {
		return errors.New("turntf.credentials requires login_name or positive node_id and user_id")
	}
	if strings.TrimSpace(c.Turntf.Credentials.Password.Value) == "" {
		return errors.New("turntf.credentials.password.value is required")
	}
	switch strings.ToLower(strings.TrimSpace(c.Turntf.Credentials.Password.Source)) {
	case "", "plain", "hashed":
	default:
		return fmt.Errorf("invalid turntf.credentials.password.source %q", c.Turntf.Credentials.Password.Source)
	}
	if c.Peer.ServerUser.NodeID <= 0 || c.Peer.ServerUser.UserID <= 0 {
		return errors.New("peer.server_user.node_id and user_id must be positive")
	}
	if strings.TrimSpace(c.Peer.RemoteRule) == "" {
		return errors.New("peer.remote_rule is required")
	}
	switch strings.ToLower(strings.TrimSpace(c.Audio.Backend)) {
	case "", "auto", "coreaudio", "ffmpeg":
	default:
		return fmt.Errorf("invalid audio.backend %q (expected auto, coreaudio, or ffmpeg)", c.Audio.Backend)
	}
	switch c.Audio.FrameDurationMs {
	case 0, 5, 10, 20, 40, 60:
	default:
		return fmt.Errorf("invalid audio.frame_duration_ms %d (expected 5, 10, 20, 40, or 60)", c.Audio.FrameDurationMs)
	}
	if c.Audio.BufferFrames < 0 || c.Audio.BufferFrames > 4096 {
		return fmt.Errorf("invalid audio.buffer_frames %d (expected 0..4096)", c.Audio.BufferFrames)
	}
	if err := validatePort("audio.local_rtp_port", c.Audio.LocalRTPPort); err != nil {
		return err
	}
	if err := validatePort("audio.local_rtcp_port", c.Audio.LocalRTCPPort); err != nil {
		return err
	}
	if err := validatePort("audio.relay_udp_port", c.Audio.RelayUDPPort); err != nil {
		return err
	}
	if c.Audio.LocalRTPPort == c.Audio.LocalRTCPPort || c.Audio.LocalRTPPort == c.Audio.RelayUDPPort || c.Audio.LocalRTCPPort == c.Audio.RelayUDPPort {
		return errors.New("audio local_rtp_port, local_rtcp_port, and relay_udp_port must be distinct")
	}
	switch strings.ToLower(strings.TrimSpace(c.Media.Backend)) {
	case "", "auto", "media-control", "applescript":
	default:
		return fmt.Errorf("invalid media.backend %q (expected auto, media-control, or applescript)", c.Media.Backend)
	}
	if c.Media.PollInterval.Duration <= 0 {
		return errors.New("media.poll_interval must be positive")
	}
	if c.Probe.Interval.Duration <= 0 {
		return errors.New("probe.interval must be positive")
	}
	if c.Probe.Timeout.Duration <= 0 {
		return errors.New("probe.timeout must be positive")
	}
	if c.Probe.DirectThresholdRTT.Duration <= 0 {
		return errors.New("probe.direct_threshold_rtt must be positive")
	}
	if c.Probe.UpSuccessCount <= 0 {
		return errors.New("probe.up_success_count must be positive")
	}
	if c.Probe.DownFailCount <= 0 {
		return errors.New("probe.down_fail_count must be positive")
	}
	for _, rawIP := range c.Probe.FallbackLANIPs {
		if _, err := netip.ParseAddr(strings.TrimSpace(rawIP)); err != nil {
			return fmt.Errorf("invalid probe.fallback_lan_ips entry %q: %w", rawIP, err)
		}
	}
	return nil
}

func validatePort(field string, port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("%s must be between 1 and 65535 (got %d)", field, port)
	}
	return nil
}
