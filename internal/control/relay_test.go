package control

import (
	"context"
	"sync"
	"testing"
	"time"

	turntf "github.com/tursom/turntf-go"

	"github.com/tursom/turntf-speaker/internal/tunnelpb"
)

func TestUDPRelayHandshakeAndDataFlow(t *testing.T) {
	serverUser := turntf.UserRef{NodeID: 4096, UserID: 1036}
	session := turntf.SessionRef{ServingNodeID: 4096, SessionID: "sess-1"}

	var mu sync.Mutex
	var sent []turntf.SendPacketInput
	var bus *SignalingBus

	fc := &fakePacketClient{
		loggedIn: true,
		login:    turntf.LoginInfo{SessionRef: session},
	}
	fc.onSend = func(input turntf.SendPacketInput) {
		mu.Lock()
		sent = append(sent, input)
		mu.Unlock()

		env, err := DecodePacketFrame(input.Body)
		if err != nil {
			t.Errorf("DecodePacketFrame error: %v", err)
			return
		}
		if openReq := env.GetOpenRequest(); openReq != nil {
			if openReq.GetRule() != "audio" || openReq.GetNetwork() != tunnelpb.Network_NETWORK_UDP {
				t.Errorf("unexpected open request: %+v", openReq)
				return
			}
			respFrame, err := EncodePacketFrame(&tunnelpb.TunnelEnvelope{
				ProtocolVersion: TunnelProtocolVersion,
				AssociationId:   env.GetAssociationId(),
				Body: &tunnelpb.TunnelEnvelope_OpenResponse{
					OpenResponse: &tunnelpb.OpenResponse{Accepted: true},
				},
			})
			if err != nil {
				t.Errorf("EncodePacketFrame error: %v", err)
				return
			}
			go bus.Handler().OnPacket(context.Background(), turntf.Packet{
				Sender: serverUser,
				Body:   respFrame,
			})
		}
	}

	bus = NewSignalingBusWithClient(fc, nil)
	relay := NewUDPRelay(bus, UDPRelayConfig{
		ServerUser:       serverUser,
		RemoteRule:       "audio",
		HandshakeTimeout: 2 * time.Second,
		UDPIdleTimeout:   time.Minute,
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := relay.Start(ctx); err != nil {
		t.Fatalf("relay.Start error: %v", err)
	}
	defer relay.Close()

	if err := relay.Send([]byte("rtp-packet-1")); err != nil {
		t.Fatalf("relay.Send error: %v", err)
	}
	if err := relay.Send([]byte("rtp-packet-2")); err != nil {
		t.Fatalf("relay.Send error: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, pktsSent, _, _, _ := relay.Stats()
		if pktsSent >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	state, pktsSent, bytesSent, _, opens := relay.Stats()
	if state != "open" || pktsSent != 2 || bytesSent != uint64(len("rtp-packet-1")+len("rtp-packet-2")) || opens != 1 {
		t.Fatalf("unexpected relay stats: state=%s pkts=%d bytes=%d opens=%d", state, pktsSent, bytesSent, opens)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sent) < 3 {
		t.Fatalf("expected at least 3 sent frames (1 open + 2 data), got %d", len(sent))
	}
	if sent[0].DeliveryMode != turntf.DeliveryModeRouteRetry {
		t.Fatalf("expected open request to use RouteRetry, got %v", sent[0].DeliveryMode)
	}
	if sent[1].DeliveryMode != turntf.DeliveryModeBestEffort || sent[2].DeliveryMode != turntf.DeliveryModeBestEffort {
		t.Fatalf("expected data packets to use BestEffort")
	}
}

func TestUDPRelayRefreshSendsIdempotentOpenAndClosesOnReject(t *testing.T) {
	serverUser := turntf.UserRef{NodeID: 4096, UserID: 1036}
	session := turntf.SessionRef{ServingNodeID: 4096, SessionID: "sess-1"}

	var mu sync.Mutex
	var openCount int
	var bus *SignalingBus
	rejectNext := false

	fc := &fakePacketClient{
		loggedIn: true,
		login:    turntf.LoginInfo{SessionRef: session},
	}
	fc.onSend = func(input turntf.SendPacketInput) {
		env, err := DecodePacketFrame(input.Body)
		if err != nil {
			return
		}
		if env.GetOpenRequest() == nil {
			return
		}
		mu.Lock()
		openCount++
		reject := rejectNext
		mu.Unlock()

		respFrame, _ := EncodePacketFrame(&tunnelpb.TunnelEnvelope{
			ProtocolVersion: TunnelProtocolVersion,
			AssociationId:   env.GetAssociationId(),
			Body: &tunnelpb.TunnelEnvelope_OpenResponse{
				OpenResponse: &tunnelpb.OpenResponse{
					Accepted: !reject,
					Code:     "session_unavailable",
				},
			},
		})
		go bus.Handler().OnPacket(context.Background(), turntf.Packet{
			Sender: serverUser,
			Body:   respFrame,
		})
	}

	bus = NewSignalingBusWithClient(fc, nil)
	relay := NewUDPRelay(bus, UDPRelayConfig{
		ServerUser:       serverUser,
		RemoteRule:       "audio",
		HandshakeTimeout: 2 * time.Second,
		UDPIdleTimeout:   time.Minute,
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := relay.Start(ctx); err != nil {
		t.Fatalf("relay.Start error: %v", err)
	}
	defer relay.Close()

	if err := relay.Send([]byte("pkt-1")); err != nil {
		t.Fatalf("relay.Send error: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, pkts, _, _, _ := relay.Stats()
		if state == "open" && pkts >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state, _, _, _, _ := relay.Stats(); state != "open" {
		t.Fatalf("expected open relay state, got %s", state)
	}

	// First refresh keeps association open.
	relay.Refresh()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		cnt := openCount
		mu.Unlock()
		if cnt >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state, _, _, _, _ := relay.Stats(); state != "open" {
		t.Fatalf("expected relay to stay open after accepted refresh, got %s", state)
	}

	// Rejected refresh closes the stale association so next Send opens a new one.
	mu.Lock()
	rejectNext = true
	mu.Unlock()
	relay.Refresh()

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		state, _, _, _, _ := relay.Stats()
		if state == "idle" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state, _, _, _, _ := relay.Stats(); state != "idle" {
		t.Fatalf("expected relay to close to idle after rejected refresh, got %s", state)
	}
}
