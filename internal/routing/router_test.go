package routing

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type mockRelaySink struct {
	mu   sync.Mutex
	pkts [][]byte
}

func (m *mockRelaySink) Send(payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pkts = append(m.pkts, append([]byte(nil), payload...))
	return nil
}

func (m *mockRelaySink) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pkts)
}

type mockDirectSender struct {
	mu      sync.Mutex
	target  string
	pkts    [][]byte
	nextErr error
	closed  bool
}

func (m *mockDirectSender) Write(payload []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nextErr != nil {
		return 0, m.nextErr
	}
	m.pkts = append(m.pkts, append([]byte(nil), payload...))
	return len(payload), nil
}

func (m *mockDirectSender) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func (m *mockDirectSender) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pkts)
}

func TestRouterHysteresisAndLowestRTTSelection(t *testing.T) {
	relay := &mockRelaySink{}
	senders := make(map[string]*mockDirectSender)
	var mu sync.Mutex

	r := NewRouter(RouterConfig{
		DirectThresholdRTT: 80 * time.Millisecond,
		UpSuccessCount:     2,
		DownFailCount:      3,
		DialDirect: func(ip string, _ int) (DirectSender, error) {
			mu.Lock()
			defer mu.Unlock()
			s := &mockDirectSender{target: ip}
			senders[ip] = s
			return s, nil
		},
	}, relay)
	defer r.Close()

	// Starts in RELAY.
	if snap := r.Snapshot(); snap.Mode != ModeRelay {
		t.Fatalf("expected initial mode RELAY, got %s", snap.Mode)
	}
	if err := r.ForwardPacket([]byte("p0")); err != nil {
		t.Fatalf("ForwardPacket error: %v", err)
	}
	if relay.count() != 1 {
		t.Fatalf("expected 1 relay packet, got %d", relay.count())
	}

	r.UpdateCandidates([]string{"192.168.1.10", "192.168.1.20"}, 5000, 5002)

	// Round 1: both succeed <80ms, should NOT upgrade yet (need 2 consecutive rounds).
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", RTT: 15 * time.Millisecond},
		{IP: "192.168.1.20", RTT: 4 * time.Millisecond},
	})
	if snap := r.Snapshot(); snap.Mode != ModeRelay {
		t.Fatalf("expected RELAY after 1 round, got %s", snap.Mode)
	}

	// Round 2: both succeed <80ms -> upgrade to DIRECT picking lowest RTT (192.168.1.20).
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", RTT: 12 * time.Millisecond},
		{IP: "192.168.1.20", RTT: 3 * time.Millisecond},
	})
	if snap := r.Snapshot(); snap.Mode != ModeDirect || snap.ActiveIP != "192.168.1.20" || snap.Target != "192.168.1.20:5000" {
		t.Fatalf("expected DIRECT to 192.168.1.20:5000, got %+v", snap)
	}

	if err := r.ForwardPacket([]byte("p1")); err != nil {
		t.Fatalf("ForwardPacket error: %v", err)
	}
	if senders["192.168.1.20"].count() != 1 || relay.count() != 1 {
		t.Fatalf("expected p1 on direct sender")
	}

	// Single probe failure must NOT downgrade to RELAY.
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.20", Err: errors.New("timeout")}})
	if snap := r.Snapshot(); snap.Mode != ModeDirect {
		t.Fatalf("single probe failure should stay DIRECT, got %s", snap.Mode)
	}

	// Success resets consecutive fail counter.
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.20", RTT: 5 * time.Millisecond}})
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.20", Err: errors.New("timeout")}})
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.20", Err: errors.New("timeout")}})
	if snap := r.Snapshot(); snap.Mode != ModeDirect {
		t.Fatalf("2 failures after reset should stay DIRECT, got %s", snap.Mode)
	}

	// 3rd consecutive failure -> downgrade to RELAY.
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.20", Err: errors.New("timeout")}})
	if snap := r.Snapshot(); snap.Mode != ModeRelay || snap.ActiveIP != "" {
		t.Fatalf("3 consecutive failures should downgrade to RELAY, got %+v", snap)
	}
}

func TestRouterDowngradesImmediatelyOnNetworkUnreachableWrite(t *testing.T) {
	relay := &mockRelaySink{}
	sender := &mockDirectSender{}
	r := NewRouter(RouterConfig{
		UpSuccessCount: 2,
		DownFailCount:  3,
		DialDirect: func(string, int) (DirectSender, error) {
			return sender, nil
		},
	}, relay)
	defer r.Close()

	r.UpdateCandidates([]string{"192.168.1.50"}, 5000, 5002)
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.50", RTT: 5 * time.Millisecond}})
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.50", RTT: 5 * time.Millisecond}})
	if r.Snapshot().Mode != ModeDirect {
		t.Fatalf("expected DIRECT mode")
	}

	sender.mu.Lock()
	sender.nextErr = syscall.ENETUNREACH
	sender.mu.Unlock()

	if err := r.ForwardPacket([]byte("p-failover")); err != nil {
		t.Fatalf("expected failover to relay without dropping packet, got err: %v", err)
	}
	if r.Snapshot().Mode != ModeRelay {
		t.Fatalf("expected immediate downgrade to RELAY on ENETUNREACH")
	}
	if relay.count() != 1 {
		t.Fatalf("expected failover packet to be sent via relay immediately")
	}
}

func TestRouterDowngradesWhenFallbackActiveIPDropsFromDynamicLanInfo(t *testing.T) {
	relay := &mockRelaySink{}
	r := NewRouter(RouterConfig{
		UpSuccessCount: 2,
		DownFailCount:  3,
		FallbackLANIPs: []string{"192.168.1.50"},
		DialDirect: func(ip string, _ int) (DirectSender, error) {
			return &mockDirectSender{target: ip}, nil
		},
	}, relay)
	defer r.Close()

	// Phone dynamically advertises 192.168.1.50 (which is also in fallback_lan_ips).
	r.UpdateCandidates([]string{"192.168.1.50"}, 5000, 5002)
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.50", RTT: 4 * time.Millisecond}})
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.50", RTT: 4 * time.Millisecond}})
	if snap := r.Snapshot(); snap.Mode != ModeDirect || snap.ActiveIP != "192.168.1.50" {
		t.Fatalf("expected DIRECT to 192.168.1.50, got %+v", snap)
	}

	// Phone switches to cellular and reports empty lan_ips.
	r.UpdateCandidates(nil, 5000, 5002)
	if snap := r.Snapshot(); snap.Mode != ModeRelay || snap.ActiveIP != "" {
		t.Fatalf("expected immediate downgrade to RELAY when dynamic IP dropped, got %+v", snap)
	}
	// Fallback candidate should still remain tracked with cleared upSuccess.
	if snap := r.Snapshot(); len(snap.Candidates) != 1 || snap.Candidates[0].ConsecutiveSuccess != 0 {
		t.Fatalf("expected fallback candidate reset with 0 consecutive success, got %+v", snap.Candidates)
	}
}

func TestRouterSwitchesDirectlyToAnotherQualifiedIPOnActiveFailure(t *testing.T) {
	relay := &mockRelaySink{}
	r := NewRouter(RouterConfig{
		DirectThresholdRTT: 80 * time.Millisecond,
		UpSuccessCount:     2,
		DownFailCount:      3,
		DialDirect: func(ip string, _ int) (DirectSender, error) {
			return &mockDirectSender{target: ip}, nil
		},
	}, relay)
	defer r.Close()

	r.UpdateCandidates([]string{"192.168.1.10", "10.0.0.20"}, 5000, 5002)
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", RTT: 3 * time.Millisecond},
		{IP: "10.0.0.20", Err: errors.New("timeout")},
	})
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", RTT: 3 * time.Millisecond},
		{IP: "10.0.0.20", Err: errors.New("timeout")},
	})
	if snap := r.Snapshot(); snap.Mode != ModeDirect || snap.ActiveIP != "192.168.1.10" {
		t.Fatalf("expected DIRECT 192.168.1.10, got %+v", snap)
	}

	// Target switches Wi-Fi: old IP fails while new IP qualifies.
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", Err: errors.New("timeout")},
		{IP: "10.0.0.20", RTT: 5 * time.Millisecond},
	})
	if !r.ProbeHint().ActiveFailing {
		t.Fatalf("expected ProbeHint.ActiveFailing after first failure")
	}
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", Err: errors.New("timeout")},
		{IP: "10.0.0.20", RTT: 5 * time.Millisecond},
	})
	r.EvaluateProbeRound([]ProbeOutcome{
		{IP: "192.168.1.10", Err: errors.New("timeout")},
		{IP: "10.0.0.20", RTT: 5 * time.Millisecond},
	})

	snap := r.Snapshot()
	if snap.Mode != ModeDirect || snap.ActiveIP != "10.0.0.20" {
		t.Fatalf("expected direct switchover to 10.0.0.20 without RELAY detour, got %+v", snap)
	}
}

type fakeProber struct {
	mu     sync.Mutex
	probed []string
	fn     func(ip string) (time.Duration, error)
}

func (p *fakeProber) Probe(_ context.Context, ip string, _ int, _ uint64, _ time.Duration) (time.Duration, error) {
	p.mu.Lock()
	p.probed = append(p.probed, ip)
	fn := p.fn
	p.mu.Unlock()
	return fn(ip)
}

func TestRouterProbeActiveOnlyProbesActiveIP(t *testing.T) {
	prober := &fakeProber{
		fn: func(ip string) (time.Duration, error) {
			if ip == "192.168.1.10" {
				return 4 * time.Millisecond, nil
			}
			return 0, errors.New("unreachable")
		},
	}
	var activeCount atomic.Int32
	r := NewRouter(RouterConfig{
		UpSuccessCount: 2,
		DownFailCount:  3,
		Prober:         prober,
		DialDirect: func(ip string, _ int) (DirectSender, error) {
			activeCount.Add(1)
			return &mockDirectSender{target: ip}, nil
		},
	}, &mockRelaySink{})
	defer r.Close()

	r.UpdateCandidates([]string{"192.168.1.10", "192.168.1.99"}, 5000, 5002)
	r.ProbeOnce(context.Background(), 50*time.Millisecond)
	if !r.ProbeHint().WarmingUp {
		t.Fatalf("expected ProbeHint.WarmingUp after 1st successful round")
	}
	r.ProbeOnce(context.Background(), 50*time.Millisecond)
	if r.Snapshot().Mode != ModeDirect || activeCount.Load() != 1 {
		t.Fatalf("expected DIRECT mode")
	}

	prober.mu.Lock()
	prober.probed = nil
	prober.mu.Unlock()

	r.ProbeActive(context.Background(), 50*time.Millisecond)
	prober.mu.Lock()
	probed := append([]string(nil), prober.probed...)
	prober.mu.Unlock()
	if len(probed) != 1 || probed[0] != "192.168.1.10" {
		t.Fatalf("expected ProbeActive to probe only 192.168.1.10, got %v", probed)
	}
}

func TestRouterRefreshDirectRedialsSocketWithoutSpuriousTransition(t *testing.T) {
	var dials atomic.Int32
	var firstSender *mockDirectSender
	var secondSender *mockDirectSender

	r := NewRouter(RouterConfig{
		UpSuccessCount: 2,
		DownFailCount:  3,
		DialDirect: func(ip string, _ int) (DirectSender, error) {
			s := &mockDirectSender{target: ip}
			if dials.Add(1) == 1 {
				firstSender = s
			} else {
				secondSender = s
			}
			return s, nil
		},
	}, &mockRelaySink{})
	defer r.Close()

	r.UpdateCandidates([]string{"192.168.1.10"}, 5000, 5002)
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.10", RTT: 3 * time.Millisecond}})
	r.EvaluateProbeRound([]ProbeOutcome{{IP: "192.168.1.10", RTT: 3 * time.Millisecond}})

	beforeTransitions := r.Snapshot().Transitions
	r.RefreshDirect()

	if dials.Load() != 2 {
		t.Fatalf("expected RefreshDirect to re-dial socket, got dials=%d", dials.Load())
	}
	firstSender.mu.Lock()
	closed := firstSender.closed
	firstSender.mu.Unlock()
	if !closed {
		t.Fatalf("expected old direct sender to be closed on RefreshDirect")
	}
	if err := r.ForwardPacket([]byte("after-wifi-reconnect")); err != nil {
		t.Fatalf("ForwardPacket error: %v", err)
	}
	if secondSender.count() != 1 {
		t.Fatalf("expected packet on new direct sender")
	}
	if r.Snapshot().Transitions != beforeTransitions {
		t.Fatalf("expected no spurious route transition count change on RefreshDirect")
	}
}
