package audio

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type CaptureSpec struct {
	Device          string
	Bitrate         string
	FrameDurationMs int
	BufferFrames    int
	LocalRTPPort    int
	LocalRTCPPort   int
	// OnPacket, when non-nil, receives encoded RTP packets directly without a local UDP loopback hop.
	OnPacket func(payload []byte) error
}

// CapturePipeline abstracts the audio capture + Opus RTP encoder pipeline.
type CapturePipeline interface {
	Start(ctx context.Context, spec CaptureSpec) (<-chan error, error)
	Stop(ctx context.Context) error
}

// BackendReporter is optionally implemented by CapturePipeline implementations
// to report the active capture backend name ("coreaudio", "ffmpeg", etc.).
type BackendReporter interface {
	ActiveBackend() string
}

// ParseBitrateBps parses strings like "96k", "128K", or "96000" into bits per second.
func ParseBitrateBps(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 96000, nil
	}
	mult := 1
	if strings.HasSuffix(s, "k") {
		mult = 1000
		s = strings.TrimSpace(strings.TrimSuffix(s, "k"))
	} else if strings.HasSuffix(s, "kbps") {
		mult = 1000
		s = strings.TrimSpace(strings.TrimSuffix(s, "kbps"))
	} else if strings.HasSuffix(s, "bps") {
		s = strings.TrimSpace(strings.TrimSuffix(s, "bps"))
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid audio bitrate %q", raw)
	}
	bps := v * mult
	if bps < 6000 || bps > 510000 {
		return 0, fmt.Errorf("audio bitrate %d bps out of Opus range [6000..510000]", bps)
	}
	return bps, nil
}

// NewCapturePipeline builds a CapturePipeline for the configured backend ("auto", "coreaudio", or "ffmpeg").
func NewCapturePipeline(backend, ffmpegPath string, logger Logger) CapturePipeline {
	ff := &FFmpegCapture{BinaryPath: ffmpegPath, Logger: logger}
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "ffmpeg":
		return ff
	case "coreaudio":
		return NewCoreAudioCapture(logger)
	default: // "auto"
		if !CoreAudioSupported() {
			return ff
		}
		return &AutoCapture{
			Primary:  NewCoreAudioCapture(logger),
			Fallback: ff,
			Logger:   logger,
		}
	}
}

// AutoCapture tries the primary low-latency backend first and falls back to ffmpeg on startup failure.
type AutoCapture struct {
	Primary  CapturePipeline
	Fallback CapturePipeline
	Logger   Logger

	mu     sync.Mutex
	active CapturePipeline
	name   string
}

func (a *AutoCapture) Start(ctx context.Context, spec CaptureSpec) (<-chan error, error) {
	if a.Primary != nil {
		done, err := a.Primary.Start(ctx, spec)
		if err == nil {
			a.mu.Lock()
			a.active = a.Primary
			a.name = backendNameOf(a.Primary, "coreaudio")
			a.mu.Unlock()
			return done, nil
		}
		if a.Logger != nil {
			a.Logger.Printf("coreaudio capture unavailable (%v); falling back to ffmpeg", err)
		}
	}
	if a.Fallback == nil {
		return nil, fmt.Errorf("no audio capture backend available")
	}
	done, err := a.Fallback.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.active = a.Fallback
	a.name = backendNameOf(a.Fallback, "ffmpeg")
	a.mu.Unlock()
	return done, nil
}

func (a *AutoCapture) Stop(ctx context.Context) error {
	a.mu.Lock()
	active := a.active
	a.active = nil
	a.mu.Unlock()
	if active == nil {
		return nil
	}
	return active.Stop(ctx)
}

func (a *AutoCapture) ActiveBackend() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.name != "" {
		return a.name
	}
	return "auto"
}

func backendNameOf(p CapturePipeline, fallback string) string {
	if r, ok := p.(BackendReporter); ok {
		return r.ActiveBackend()
	}
	return fallback
}

// FFmpegCapture runs ffmpeg with avfoundation + libopus RTP output.
type FFmpegCapture struct {
	BinaryPath string
	Logger     Logger

	mu   sync.Mutex
	cmd  *exec.Cmd
	done chan error
}

func (f *FFmpegCapture) ActiveBackend() string { return "ffmpeg" }

func (f *FFmpegCapture) bin() string {
	if strings.TrimSpace(f.BinaryPath) != "" {
		return f.BinaryPath
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	if _, err := os.Stat("/opt/homebrew/bin/ffmpeg"); err == nil {
		return "/opt/homebrew/bin/ffmpeg"
	}
	return "ffmpeg"
}

func BuildFFmpegArgs(spec CaptureSpec) []string {
	frameDur := spec.FrameDurationMs
	if frameDur <= 0 {
		frameDur = 20
	}
	bitrate := strings.TrimSpace(spec.Bitrate)
	if bitrate == "" {
		bitrate = "96k"
	}
	rtpURL := fmt.Sprintf("rtp://127.0.0.1:%d?rtcpport=%d", spec.LocalRTPPort, spec.LocalRTCPPort)
	return []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
		"-f", "avfoundation",
		"-i", ":" + spec.Device,
		"-c:a", "libopus",
		"-b:a", bitrate,
		"-application", "lowdelay",
		"-frame_duration", strconv.Itoa(frameDur),
		"-payload_type", "96",
		"-flush_packets", "1",
		"-max_delay", "0",
		"-avioflags", "direct",
		"-f", "rtp",
		rtpURL,
	}
}

func (f *FFmpegCapture) Start(ctx context.Context, spec CaptureSpec) (<-chan error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil {
		return nil, fmt.Errorf("ffmpeg capture already running")
	}

	args := BuildFFmpegArgs(spec)
	cmd := exec.Command(f.bin(), args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	done := make(chan error, 1)
	f.cmd = cmd
	f.done = done

	go f.streamLogs(stderr)
	go func() {
		waitErr := cmd.Wait()
		f.mu.Lock()
		if f.cmd == cmd {
			f.cmd = nil
		}
		f.mu.Unlock()
		done <- waitErr
		close(done)
	}()

	if f.Logger != nil {
		f.Logger.Printf("ffmpeg started (pid=%d, device=%q, rtp=127.0.0.1:%d)", cmd.Process.Pid, spec.Device, spec.LocalRTPPort)
	}
	_ = ctx
	return done, nil
}

func (f *FFmpegCapture) streamLogs(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && f.Logger != nil {
			f.Logger.Printf("ffmpeg: %s", line)
		}
	}
}

func (f *FFmpegCapture) Stop(ctx context.Context) error {
	f.mu.Lock()
	cmd := f.cmd
	done := f.done
	f.mu.Unlock()

	if cmd == nil || cmd.Process == nil {
		return nil
	}

	_ = cmd.Process.Signal(syscall.SIGINT)

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	select {
	case err := <-done:
		return err
	case <-waitCtx.Done():
		_ = cmd.Process.Kill()
		if done != nil {
			<-done
		}
		return nil
	}
}
