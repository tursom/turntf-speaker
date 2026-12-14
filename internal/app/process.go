package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func NewUnixHTTPClient(socketPath string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
}

func QueryStatus(ctx context.Context, socketPath string, includeLogs bool) (DaemonSnapshot, error) {
	client := NewUnixHTTPClient(socketPath, 3*time.Second)
	url := "http://unix/v1/status"
	if !includeLogs {
		url += "?logs=0"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return DaemonSnapshot{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return DaemonSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return DaemonSnapshot{}, fmt.Errorf("unexpected status HTTP %d", resp.StatusCode)
	}
	var snap DaemonSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return DaemonSnapshot{}, err
	}
	return snap, nil
}

func RequestRemoteShutdown(ctx context.Context, socketPath string) error {
	client := NewUnixHTTPClient(socketPath, 3*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/shutdown", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func SendModuleAction(ctx context.Context, socketPath, moduleID, action string, params map[string]any) (ActionResponse, error) {
	body, err := json.Marshal(ActionRequest{Action: action, Params: params})
	if err != nil {
		return ActionResponse{}, err
	}
	client := NewUnixHTTPClient(socketPath, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://unix/v1/modules/%s/action", moduleID), bytes.NewReader(body))
	if err != nil {
		return ActionResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ActionResponse{}, err
	}
	defer resp.Body.Close()
	var out ActionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return ActionResponse{}, err
	}
	if !out.OK && out.Error != "" {
		return out, errors.New(out.Error)
	}
	return out, nil
}

// ReadAlivePID reads pidFile and verifies whether the process is currently alive.
func ReadAlivePID(pidFile string) (int, bool) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return 0, false
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		return 0, false
	}
	return pid, true
}

// StopRunningDaemon stops a running daemon via IPC /v1/shutdown or SIGTERM via PID file,
// waiting until the process exits so SwitchAudioSource cleanup has completed.
func StopRunningDaemon(ctx context.Context, socketPath, pidFile string) (int, error) {
	pid, alive := ReadAlivePID(pidFile)
	if socketPath != "" {
		_ = RequestRemoteShutdown(ctx, socketPath)
	}
	if alive && pid > 0 {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Signal(syscall.SIGTERM)
		}
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, stillAlive := ReadAlivePID(pidFile); !stillAlive {
			// Also verify socket is no longer accepting connections.
			if socketPath == "" {
				return pid, nil
			}
			conn, err := net.DialTimeout("unix", socketPath, 150*time.Millisecond)
			if err != nil {
				return pid, nil
			}
			_ = conn.Close()
		}
		select {
		case <-ctx.Done():
			return pid, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return pid, errors.New("timed out waiting for turntf-speaker daemon to stop")
}

// StartBackgroundDaemon spawns `turntf-speaker run -c <configPath>` detached in the background
// and waits briefly until the IPC socket responds.
func StartBackgroundDaemon(ctx context.Context, exePath, configPath, socketPath, logFile string) (int, error) {
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return 0, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return 0, err
	}
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open log file %s: %w", logFile, err)
	}

	args := []string{"run"}
	if configPath != "" {
		args = append(args, "-c", configPath)
	}
	cmd := exec.Command(exePath, args...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = lf.Close()
	_ = cmd.Process.Release()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := QueryStatus(ctx, socketPath, false); err == nil {
			return pid, nil
		}
		select {
		case <-ctx.Done():
			return pid, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return pid, fmt.Errorf("daemon started (pid %d) but IPC socket did not respond yet; check %s", pid, logFile)
}
