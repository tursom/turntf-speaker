package control

import (
	"context"
	"errors"
	"testing"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/config"
)

type fakeProber struct {
	results map[string]time.Duration
	err     error
}

func (f fakeProber) Probe(_ context.Context, ip string, _ int, _ uint64, _ time.Duration) (time.Duration, error) {
	if d, ok := f.results[ip]; ok {
		return d, nil
	}
	if f.err != nil {
		return 0, f.err
	}
	return 0, context.DeadlineExceeded
}

func TestConnectivityReportMixedClusterAndLAN(t *testing.T) {
	cfg := config.Config{
		Probe: config.ProbeConfig{
			FallbackLANIPs:   []string{"192.168.1.50", "192.168.1.99"},
			DefaultProbePort: 5002,
			Timeout:          config.Duration{Duration: 100 * time.Millisecond},
		},
		Turntf: config.TurntfConfig{
			BaseURLs: config.URLList{
				"https://ok.example.com",
				"https://authfail.example.com",
				"https://down.example.com",
			},
			Credentials: config.CredentialsConfig{
				LoginName: "mac",
				Password:  config.PasswordConfig{Source: "plain", Value: "pw"},
			},
			RequestTimeout: config.Duration{Duration: 200 * time.Millisecond},
		},
		Peer: config.PeerConfig{
			ServerUser: config.UserRefConfig{NodeID: 1068, UserID: 42},
			RemoteRule: "audio",
		},
	}
	cfg.ApplyDefaults()

	factory := func(baseURL string, handler turntf.Handler) (PacketClient, error) {
		return &fakePacketClient{
			connectFn: func(ctx context.Context) error {
				switch baseURL {
				case "https://ok.example.com":
					handler.OnLogin(ctx, turntf.LoginInfo{
						User:       turntf.User{NodeID: 1068, UserID: 10},
						SessionRef: turntf.SessionRef{ServingNodeID: 1068, SessionID: "s1"},
					})
					return nil
				case "https://authfail.example.com":
					return &turntf.ServerError{Code: "unauthorized", Message: "invalid credentials"}
				default:
					handler.OnError(ctx, errors.New("dial tcp: connection refused"))
					<-ctx.Done()
					return ctx.Err()
				}
			},
		}, nil
	}

	prober := fakeProber{
		results: map[string]time.Duration{"192.168.1.50": 4 * time.Millisecond},
	}

	report, err := TestConnectivity(context.Background(), cfg, factory, prober)
	if err != nil {
		t.Fatalf("TestConnectivity error: %v", err)
	}
	if !report.OK || report.ReachableCnt != 1 || report.TotalCnt != 3 {
		t.Fatalf("unexpected report summary: %+v", report)
	}
	if !report.Endpoints[0].OK || report.Endpoints[0].ServingNodeID != 1068 {
		t.Fatalf("expected endpoint[0] ok, got %+v", report.Endpoints[0])
	}
	if report.Endpoints[1].Status != "unauthorized" {
		t.Fatalf("expected endpoint[1] unauthorized, got %+v", report.Endpoints[1])
	}
	if report.Endpoints[2].Status != "unreachable" {
		t.Fatalf("expected endpoint[2] unreachable, got %+v", report.Endpoints[2])
	}
	if len(report.LANProbes) != 2 || !report.LANProbes[0].OK || report.LANProbes[1].OK {
		t.Fatalf("unexpected LANProbes: %+v", report.LANProbes)
	}
}
