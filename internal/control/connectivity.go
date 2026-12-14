package control

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/routing"
)

type EndpointTestResult struct {
	URL           string `json:"url"`
	OK            bool   `json:"ok"`
	Status        string `json:"status"`
	LatencyMs     int64  `json:"latency_ms"`
	ServingNodeID int64  `json:"serving_node_id,omitempty"`
	UserNodeID    int64  `json:"user_node_id,omitempty"`
	UserID        int64  `json:"user_id,omitempty"`
	Error         string `json:"error,omitempty"`
}

type LANProbeTestResult struct {
	IP        string `json:"ip"`
	Port      int    `json:"port"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

type ConnectivityReport struct {
	OK           bool                 `json:"ok"`
	TestedAt     time.Time            `json:"tested_at"`
	Summary      string               `json:"summary"`
	Endpoints    []EndpointTestResult `json:"endpoints"`
	LANProbes    []LANProbeTestResult `json:"lan_probes,omitempty"`
	ReachableCnt int                  `json:"reachable_count"`
	TotalCnt     int                  `json:"total_count"`
}

// TestConnectivity probes every configured turntf.base_url endpoint (WebSocket dial + login)
// and any configured fallback_lan_ips (TA-PING UDP probe) concurrently.
func TestConnectivity(ctx context.Context, cfg config.Config, factory ClientFactory, prober routing.Prober) (ConnectivityReport, error) {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return ConnectivityReport{}, err
	}
	urls := normalizeURLs(cfg.Turntf.BaseURLs)
	if len(urls) == 0 {
		return ConnectivityReport{}, errors.New("turntf.base_url is required")
	}

	if factory == nil {
		creds, err := cfg.Turntf.Credentials.ToTurntf()
		if err != nil {
			return ConnectivityReport{}, err
		}
		reqTimeout := cfg.Turntf.RequestTimeout.Duration
		if reqTimeout <= 0 {
			reqTimeout = config.DefaultRequestTimeout
		}
		factory = func(baseURL string, handler turntf.Handler) (PacketClient, error) {
			return turntf.NewClient(turntf.Config{
				BaseURL:        baseURL,
				Credentials:    creds,
				CursorStore:    turntf.NewMemoryCursorStore(),
				Handler:        handler,
				RequestTimeout: reqTimeout,
				PingInterval:   cfg.Turntf.PingInterval.Duration,
				TransientOnly:  true,
				RealtimeStream: true,
			})
		}
	}

	perNodeTimeout := cfg.Turntf.RequestTimeout.Duration
	if perNodeTimeout <= 0 || perNodeTimeout > defaultClusterAttemptTimeout {
		perNodeTimeout = defaultClusterAttemptTimeout
	}

	endpoints := make([]EndpointTestResult, len(urls))
	var wg sync.WaitGroup
	for i, targetURL := range urls {
		wg.Add(1)
		go func(idx int, u string) {
			defer wg.Done()
			endpoints[idx] = probeTurntfEndpoint(ctx, u, perNodeTimeout, factory)
		}(i, targetURL)
	}

	var lanResults []LANProbeTestResult
	if len(cfg.Probe.FallbackLANIPs) > 0 {
		if prober == nil {
			prober = routing.UDPProber{}
		}
		probePort := cfg.Probe.DefaultProbePort
		if probePort <= 0 {
			probePort = config.DefaultMobileProbePort
		}
		probeTimeout := cfg.Probe.Timeout.Duration
		if probeTimeout <= 0 {
			probeTimeout = config.DefaultProbeTimeout
		}
		lanResults = make([]LANProbeTestResult, len(cfg.Probe.FallbackLANIPs))
		for i, rawIP := range cfg.Probe.FallbackLANIPs {
			ip := strings.TrimSpace(rawIP)
			wg.Add(1)
			go func(idx int, targetIP string) {
				defer wg.Done()
				lanResults[idx] = probeLANEndpoint(ctx, targetIP, probePort, probeTimeout, prober)
			}(i, ip)
		}
	}
	wg.Wait()

	reachable := 0
	for _, ep := range endpoints {
		if ep.OK {
			reachable++
		}
	}

	report := ConnectivityReport{
		OK:           reachable > 0,
		TestedAt:     time.Now(),
		Endpoints:    endpoints,
		LANProbes:    lanResults,
		ReachableCnt: reachable,
		TotalCnt:     len(endpoints),
	}
	if reachable == len(endpoints) {
		report.Summary = fmt.Sprintf("All %d turntf endpoint(s) connected & authenticated", len(endpoints))
	} else if reachable > 0 {
		report.Summary = fmt.Sprintf("%d/%d turntf endpoint(s) reachable", reachable, len(endpoints))
	} else {
		report.Summary = fmt.Sprintf("0/%d turntf endpoints reachable", len(endpoints))
	}
	return report, nil
}

func probeTurntfEndpoint(ctx context.Context, targetURL string, timeout time.Duration, factory ClientFactory) EndpointTestResult {
	start := time.Now()
	handler := &endpointProbeHandler{
		errCh:   make(chan error, 1),
		loginCh: make(chan turntf.LoginInfo, 1),
	}
	client, err := factory(targetURL, handler)
	if err != nil {
		return EndpointTestResult{
			URL:       targetURL,
			OK:        false,
			Status:    classifyEndpointError(err),
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}

	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	connectErrCh := make(chan error, 1)
	go func() {
		connectErrCh <- client.Connect(attemptCtx)
	}()

	var res EndpointTestResult
	select {
	case info := <-handler.loginCh:
		res = EndpointTestResult{
			URL:           targetURL,
			OK:            true,
			Status:        "ok",
			LatencyMs:     max(1, time.Since(start).Milliseconds()),
			ServingNodeID: info.SessionRef.ServingNodeID,
			UserNodeID:    info.User.NodeID,
			UserID:        info.User.UserID,
		}
		cancel()
		_ = client.Close()
		<-connectErrCh
		return res

	case err := <-connectErrCh:
		if err == nil {
			info, ok := client.CurrentLogin()
			_ = client.Close()
			if ok {
				return EndpointTestResult{
					URL:           targetURL,
					OK:            true,
					Status:        "ok",
					LatencyMs:     max(1, time.Since(start).Milliseconds()),
					ServingNodeID: info.SessionRef.ServingNodeID,
					UserNodeID:    info.User.NodeID,
					UserID:        info.User.UserID,
				}
			}
			return EndpointTestResult{
				URL:       targetURL,
				OK:        true,
				Status:    "ok",
				LatencyMs: max(1, time.Since(start).Milliseconds()),
			}
		}
		_ = client.Close()
		return EndpointTestResult{
			URL:       targetURL,
			OK:        false,
			Status:    classifyEndpointError(err),
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}

	case err := <-handler.errCh:
		// Give loginCh a tiny moment only if login succeeded simultaneously.
		if handler.loggedIn.Load() {
			select {
			case info := <-handler.loginCh:
				cancel()
				_ = client.Close()
				<-connectErrCh
				return EndpointTestResult{
					URL:           targetURL,
					OK:            true,
					Status:        "ok",
					LatencyMs:     max(1, time.Since(start).Milliseconds()),
					ServingNodeID: info.SessionRef.ServingNodeID,
					UserNodeID:    info.User.NodeID,
					UserID:        info.User.UserID,
				}
			default:
			}
		}
		cancel()
		_ = client.Close()
		<-connectErrCh
		return EndpointTestResult{
			URL:       targetURL,
			OK:        false,
			Status:    classifyEndpointError(err),
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}
}

func probeLANEndpoint(ctx context.Context, ip string, port int, timeout time.Duration, prober routing.Prober) LANProbeTestResult {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return LANProbeTestResult{IP: ip, Port: port, OK: false, Error: err.Error()}
	}
	rtt, err := prober.Probe(ctx, addr.Unmap().String(), port, 1, timeout)
	if err != nil {
		return LANProbeTestResult{IP: ip, Port: port, OK: false, Error: err.Error()}
	}
	return LANProbeTestResult{
		IP:        ip,
		Port:      port,
		OK:        true,
		LatencyMs: rtt.Milliseconds(),
	}
}

type endpointProbeHandler struct {
	loggedIn atomic.Bool
	loginCh  chan turntf.LoginInfo
	errCh    chan error
}

func (h *endpointProbeHandler) OnLogin(_ context.Context, info turntf.LoginInfo) {
	h.loggedIn.Store(true)
	select {
	case h.loginCh <- info:
	default:
	}
}

func (h *endpointProbeHandler) OnMessage(context.Context, turntf.Message) {}
func (h *endpointProbeHandler) OnPacket(context.Context, turntf.Packet)   {}

func (h *endpointProbeHandler) OnError(_ context.Context, err error) {
	if !h.loggedIn.Load() && err != nil {
		select {
		case h.errCh <- err:
		default:
		}
	}
}

func (h *endpointProbeHandler) OnDisconnect(context.Context, error) {}

func classifyEndpointError(err error) string {
	if err == nil {
		return "ok"
	}
	var srvErr *turntf.ServerError
	if errors.As(err, &srvErr) {
		if srvErr.Code == "unauthorized" {
			return "unauthorized"
		}
		return "server_error"
	}
	var certErr x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var unknownAuthErr x509.UnknownAuthorityError
	if errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &unknownAuthErr) {
		return "tls_error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "x509:") || strings.Contains(msg, "tls:") {
		return "tls_error"
	}
	if strings.Contains(msg, "unauthorized") {
		return "unauthorized"
	}
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") || strings.Contains(msg, "eof") {
		return "unreachable"
	}
	return "error"
}
