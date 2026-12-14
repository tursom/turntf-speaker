package routing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const (
	PingPrefix = "TA-PING"
	PongPrefix = "TA-PONG"
)

// EncodePing formats a TA-PING probe message: "TA-PING <seq> <unix_ms>".
func EncodePing(seq uint64, unixMs int64) []byte {
	return []byte(fmt.Sprintf("%s %d %d", PingPrefix, seq, unixMs))
}

// EncodePong formats a TA-PONG reply message: "TA-PONG <seq> <unix_ms>".
func EncodePong(seq uint64, unixMs int64) []byte {
	return []byte(fmt.Sprintf("%s %d %d", PongPrefix, seq, unixMs))
}

// ParseProbeMessage parses either a TA-PING or TA-PONG packet with the given expected prefix.
func ParseProbeMessage(data []byte, expectedPrefix string) (seq uint64, unixMs int64, err error) {
	fields := strings.Fields(strings.TrimSpace(string(data)))
	if len(fields) != 3 {
		return 0, 0, fmt.Errorf("invalid probe packet field count %d", len(fields))
	}
	if fields[0] != expectedPrefix {
		return 0, 0, fmt.Errorf("unexpected probe prefix %q (want %q)", fields[0], expectedPrefix)
	}
	seq, err = strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid probe seq %q: %w", fields[1], err)
	}
	unixMs, err = strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid probe unix_ms %q: %w", fields[2], err)
	}
	return seq, unixMs, nil
}

// MatchPong validates a TA-PONG payload against the expected seq and unix_ms.
func MatchPong(data []byte, expectedSeq uint64, expectedUnixMs int64) bool {
	seq, unixMs, err := ParseProbeMessage(data, PongPrefix)
	if err != nil {
		return false
	}
	return seq == expectedSeq && unixMs == expectedUnixMs
}

// Prober probes one candidate LAN IP:port and measures RTT.
type Prober interface {
	Probe(ctx context.Context, ip string, port int, seq uint64, timeout time.Duration) (time.Duration, error)
}

// UDPProber sends TA-PING over UDP and waits for a matching TA-PONG.
type UDPProber struct{}

func (UDPProber) Probe(ctx context.Context, ip string, port int, seq uint64, timeout time.Duration) (time.Duration, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return 0, fmt.Errorf("parse probe ip %q: %w", ip, err)
	}
	if port <= 0 || port > 65535 {
		return 0, fmt.Errorf("invalid probe port %d", port)
	}

	network := "udp4"
	if addr.Is6() {
		network = "udp6"
	}
	remote := &net.UDPAddr{
		IP:   addr.AsSlice(),
		Port: port,
		Zone: addr.Zone(),
	}

	conn, err := net.DialUDP(network, nil, remote)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	sentAt := time.Now()
	unixMs := sentAt.UnixMilli()
	deadline := sentAt.Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return 0, err
	}

	if _, err := conn.Write(EncodePing(seq, unixMs)); err != nil {
		return 0, err
	}

	buf := make([]byte, 256)
	for {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		n, err := conn.Read(buf)
		if err != nil {
			return 0, err
		}
		if MatchPong(buf[:n], seq, unixMs) {
			return time.Since(sentAt), nil
		}
		// Ignore stale/malformed packets and continue waiting until deadline.
		if errors.Is(ctx.Err(), context.Canceled) {
			return 0, ctx.Err()
		}
	}
}
