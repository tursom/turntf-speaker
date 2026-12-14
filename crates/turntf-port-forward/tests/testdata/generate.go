// Run `go run ./tests/testdata/generate.go` from this crate to regenerate fixtures.
package main

import (
	"fmt"
	"os"

	"github.com/tursom/turntf-speaker/internal/control"
	pb "github.com/tursom/turntf-speaker/internal/tunnelpb"
)

func main() {
	s := &pb.SessionRef{ServingNodeId: 4096, SessionId: "sess-1"}
	for name, env := range map[string]*pb.TunnelEnvelope{
		"open": {SourceSession: s, Body: &pb.TunnelEnvelope_OpenRequest{OpenRequest: &pb.OpenRequest{
			Rule: "audio", Network: pb.Network_NETWORK_UDP, SourceSession: s,
		}}},
		"accepted": {Body: &pb.TunnelEnvelope_OpenResponse{OpenResponse: &pb.OpenResponse{Accepted: true}}},
		"data":     {SourceSession: s, Body: &pb.TunnelEnvelope_Data{Data: &pb.Data{Payload: []byte{0x80, 0x60, 0, 0xff}}}},
		"half":     {Body: &pb.TunnelEnvelope_HalfClose{HalfClose: &pb.HalfClose{}}},
		"close":    {SourceSession: s, Body: &pb.TunnelEnvelope_Close{Close: &pb.Close{Code: "idle_timeout"}}},
	} {
		env.ProtocolVersion = control.TunnelProtocolVersion
		env.AssociationId = []byte("0123456789abcdef")
		frame, err := control.EncodePacketFrame(env)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile("tests/testdata/"+name+".hex", []byte(fmt.Sprintf("%x\n", frame)), 0644); err != nil {
			panic(err)
		}
	}
}
