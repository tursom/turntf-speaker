package app

import (
	"context"
	"encoding/json"
	"time"
)

type ModuleState string

const (
	StateStopped  ModuleState = "stopped"
	StateStarting ModuleState = "starting"
	StateRunning  ModuleState = "running"
	StateStopping ModuleState = "stopping"
	StateError    ModuleState = "error"
)

// ActionDescriptor advertises a runtime control action to CLI and UI clients.
// New modules automatically surface controls in the UI without hardcoding.
type ActionDescriptor struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Kind    string   `json:"kind"` // "button" | "choice"
	Param   string   `json:"param,omitempty"`
	Options []string `json:"options,omitempty"`
	Current string   `json:"current,omitempty"`
}

// ModuleSnapshot is the standardized status payload returned by every feature module.
type ModuleSnapshot struct {
	ID          string             `json:"id"`
	DisplayName string             `json:"display_name"`
	Description string             `json:"description"`
	Enabled     bool               `json:"enabled"`
	State       ModuleState        `json:"state"`
	Summary     string             `json:"summary"`
	LastError   string             `json:"last_error,omitempty"`
	UpdatedAt   time.Time          `json:"updated_at"`
	Actions     []ActionDescriptor `json:"actions,omitempty"`
	Details     any                `json:"details,omitempty"`
}

// Module is the extension contract for all features managed by the daemon.
type Module interface {
	ID() string
	DisplayName() string
	Description() string
	DefaultEnabled() bool
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Snapshot() ModuleSnapshot
	HandleAction(ctx context.Context, action string, params map[string]any) (any, error)
}

// TurntfStatus describes the shared turntf /ws/realtime control-plane connection.
type TurntfStatus struct {
	BaseURL     string   `json:"base_url"`
	BaseURLs    []string `json:"base_urls,omitempty"`
	Connected   bool     `json:"connected"`
	LoginCount  uint64   `json:"login_count"`
	SessionID   string   `json:"session_id,omitempty"`
	ServingNode int64    `json:"serving_node_id,omitempty"`
	LastError   string   `json:"last_error,omitempty"`
	PeerNodeID  int64    `json:"peer_node_id"`
	PeerUserID  int64    `json:"peer_user_id"`
	PeerRule    string   `json:"peer_rule"`
}

// LogEntry is a timestamped line stored in the daemon ring buffer for UI display.
type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
}

// DaemonSnapshot is returned by GET /v1/status and `turntf-speaker status --json`.
type DaemonSnapshot struct {
	Running    bool             `json:"running"`
	PID        int              `json:"pid"`
	StartedAt  time.Time        `json:"started_at"`
	UptimeSec  int64            `json:"uptime_sec"`
	ConfigPath string           `json:"config_path,omitempty"`
	SocketPath string           `json:"socket_path,omitempty"`
	Turntf     TurntfStatus     `json:"turntf"`
	Modules    []ModuleSnapshot `json:"modules"`
	Logs       []LogEntry       `json:"logs,omitempty"`
}

type ActionRequest struct {
	Action string         `json:"action"`
	Params map[string]any `json:"params,omitempty"`
}

type ActionResponse struct {
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func DecodeJSON(data []byte, dst any) error {
	return json.Unmarshal(data, dst)
}
