package routing

import (
	"net"
	"testing"
)

type sourceSender struct{ ip string }

func (s sourceSender) LocalAddr() net.Addr         { return &net.UDPAddr{IP: net.ParseIP(s.ip), Port: 50000} }
func (s sourceSender) Write(p []byte) (int, error) { return len(p), nil }
func (s sourceSender) Close() error                { return nil }

func TestDirectSourceIP(t *testing.T) {
	r := new(Router)
	if r.DirectSourceIP() != "" {
		t.Fatal("unconnected")
	}
	for _, ip := range []string{"192.168.0.50", "192.168.101.97", "10.1.0.2"} {
		r.route.Store(&activeRoute{mode: ModeDirect, sender: sourceSender{ip}})
		if r.DirectSourceIP() != ip {
			t.Fatal(ip)
		}
	}
	for _, ip := range []string{"127.0.0.1", "203.0.113.1", "::1", "0.0.0.0"} {
		r.route.Store(&activeRoute{mode: ModeDirect, sender: sourceSender{ip}})
		if r.DirectSourceIP() != "" {
			t.Fatal(ip)
		}
	}
	r.route.Store(&activeRoute{mode: ModeRelay})
	if r.DirectSourceIP() != "" {
		t.Fatal("relay")
	}
}
