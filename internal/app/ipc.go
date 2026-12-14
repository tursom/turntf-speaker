package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func (d *Daemon) startIPC() error {
	sockPath := d.cfg.Daemon.SocketPath
	if sockPath == "" {
		return nil
	}
	// Remove stale socket file if no live process owns it.
	if _, err := os.Stat(sockPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("control socket %s is already active", sockPath)
		}
		_ = os.Remove(sockPath)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix socket %s: %w", sockPath, err)
	}
	_ = os.Chmod(sockPath, 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", d.handleHTTPStatus)
	mux.HandleFunc("/v1/logs", d.handleHTTPLogs)
	mux.HandleFunc("/v1/shutdown", d.handleHTTPShutdown)
	mux.HandleFunc("/v1/modules/", d.handleHTTPModule)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	d.ipcListener = ln
	d.ipcServer = srv

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.logger.Printf("ipc server error: %v", err)
		}
	}()
	return nil
}

func (d *Daemon) stopIPC() {
	if d.ipcServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = d.ipcServer.Shutdown(ctx)
		cancel()
	}
	if d.ipcListener != nil {
		_ = d.ipcListener.Close()
	}
}

func (d *Daemon) handleHTTPStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	includeLogs := r.URL.Query().Get("logs") != "0"
	writeJSON(w, http.StatusOK, d.Snapshot(includeLogs))
}

func (d *Daemon) handleHTTPLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": d.logger.Snapshot()})
}

func (d *Daemon) handleHTTPShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true})
	go d.RequestShutdown()
}

func (d *Daemon) handleHTTPModule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/modules/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 {
		writeJSONError(w, http.StatusNotFound, "invalid module path")
		return
	}
	moduleID, op := parts[0], parts[1]

	switch op {
	case "enable":
		if err := d.EnableModule(moduleID); err != nil {
			writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, ActionResponse{OK: true})
	case "disable":
		if err := d.DisableModule(moduleID); err != nil {
			writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, ActionResponse{OK: true})
	case "action":
		var req ActionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error()})
			return
		}
		res, err := d.HandleModuleAction(r.Context(), moduleID, req.Action, req.Params)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, ActionResponse{OK: true, Result: res})
	default:
		writeJSONError(w, http.StatusNotFound, "unknown module operation")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data = append(data, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ActionResponse{OK: false, Error: msg})
}
