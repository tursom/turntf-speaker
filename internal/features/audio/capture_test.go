package audio

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestParseBitrateBps(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 96000, false},
		{"96k", 96000, false},
		{"128K", 128000, false},
		{"64kbps", 64000, false},
		{"48000", 48000, false},
		{"48000bps", 48000, false},
		{"bad", 0, true},
		{"1000", 0, true},
		{"900k", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseBitrateBps(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseBitrateBps(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("ParseBitrateBps(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestBuildFFmpegArgsLowLatency(t *testing.T) {
	args := BuildFFmpegArgs(CaptureSpec{
		Device:          "BlackHole 2ch",
		Bitrate:         "128k",
		FrameDurationMs: 10,
		LocalRTPPort:    15000,
		LocalRTCPPort:   15001,
	})
	for _, want := range []string{"nobuffer", "low_delay", "-probesize", "32", "-flush_packets", "1", "-max_delay", "0", "direct", "10", "128k"} {
		if !slices.Contains(args, want) {
			t.Fatalf("expected %q in ffmpeg args %v", want, args)
		}
	}
}

type failingCapture struct{ err error }

func (f failingCapture) Start(context.Context, CaptureSpec) (<-chan error, error) {
	return nil, f.err
}
func (f failingCapture) Stop(context.Context) error { return nil }
func (f failingCapture) ActiveBackend() string      { return "coreaudio" }

type stubNamedCapture struct {
	fakeCapture
	name string
}

func (s *stubNamedCapture) ActiveBackend() string { return s.name }

func TestAutoCaptureFallbackAndPrimary(t *testing.T) {
	fb := &stubNamedCapture{name: "ffmpeg"}
	auto := &AutoCapture{
		Primary:  failingCapture{err: errors.New("no coreaudio")},
		Fallback: fb,
	}
	if _, err := auto.Start(context.Background(), CaptureSpec{}); err != nil {
		t.Fatalf("AutoCapture fallback Start failed: %v", err)
	}
	if got := auto.ActiveBackend(); got != "ffmpeg" {
		t.Fatalf("expected active backend ffmpeg, got %q", got)
	}
	if !fb.started {
		t.Fatalf("expected fallback capture to start")
	}
	if err := auto.Stop(context.Background()); err != nil {
		t.Fatalf("AutoCapture Stop failed: %v", err)
	}
	if !fb.stopped {
		t.Fatalf("expected fallback capture to stop")
	}

	prim := &stubNamedCapture{name: "coreaudio"}
	auto2 := &AutoCapture{
		Primary:  prim,
		Fallback: &stubNamedCapture{name: "ffmpeg"},
	}
	if _, err := auto2.Start(context.Background(), CaptureSpec{}); err != nil {
		t.Fatalf("AutoCapture primary Start failed: %v", err)
	}
	if got := auto2.ActiveBackend(); got != "coreaudio" {
		t.Fatalf("expected active backend coreaudio, got %q", got)
	}
	_ = auto2.Stop(context.Background())
}

func TestCoreAudioInfo(t *testing.T) {
	if CoreAudioSupported() {
		ver, _ := CoreAudioCaptureInfo("BlackHole 2ch")
		if ver == "" {
			t.Fatalf("expected non-empty libopus version string")
		}
	}
}
