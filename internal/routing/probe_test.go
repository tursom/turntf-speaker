package routing

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestPingPongCodecAndFiltering(t *testing.T) {
	ping := EncodePing(42, 1765627200500)
	if string(ping) != "TA-PING 42 1765627200500" {
		t.Fatalf("unexpected ping encoding: %q", string(ping))
	}
	seq, ts, err := ParseProbeMessage(ping, PingPrefix)
	if err != nil || seq != 42 || ts != 1765627200500 {
		t.Fatalf("ParseProbeMessage failed: seq=%d ts=%d err=%v", seq, ts, err)
	}

	pong := EncodePong(42, 1765627200500)
	if !MatchPong(pong, 42, 1765627200500) {
		t.Fatalf("expected MatchPong to accept valid reply")
	}
	if MatchPong(pong, 43, 1765627200500) {
		t.Fatalf("expected MatchPong to reject mismatched seq")
	}
	if MatchPong(pong, 42, 1765627200501) {
		t.Fatalf("expected MatchPong to reject mismatched unix_ms")
	}
	if MatchPong([]byte("GARBAGE 42 1765627200500"), 42, 1765627200500) {
		t.Fatalf("expected MatchPong to reject wrong prefix")
	}
	if MatchPong([]byte("TA-PONG 42"), 42, 1765627200500) {
		t.Fatalf("expected MatchPong to reject truncated packet")
	}
	if MatchPong([]byte("TA-PONG 42 1765627200500 extra"), 42, 1765627200500) {
		t.Fatalf("expected MatchPong to reject extra tokens")
	}
}

func TestUDPProberIgnoresStaleAndMalformedReplies(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP error: %v", err)
	}
	defer srv.Close()

	go func() {
		buf := make([]byte, 256)
		for {
			n, addr, err := srv.ReadFromUDP(buf)
			if err != nil {
				return
			}
			seq, ts, err := ParseProbeMessage(buf[:n], PingPrefix)
			if err != nil {
				continue
			}
			// Send stale/corrupted responses first, then the matching TA-PONG.
			_, _ = srv.WriteToUDP([]byte("BAD-PACKET"), addr)
			_, _ = srv.WriteToUDP(EncodePong(seq-1, ts), addr)
			_, _ = srv.WriteToUDP(EncodePong(seq, ts+1), addr)
			_, _ = srv.WriteToUDP(EncodePong(seq, ts), addr)
		}
	}()

	port := srv.LocalAddr().(*net.UDPAddr).Port
	rtt, err := (UDPProber{}).Probe(context.Background(), "127.0.0.1", port, 7, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if rtt < 0 || rtt > 500*time.Millisecond {
		t.Fatalf("unexpected RTT: %v", rtt)
	}
}
