//go:build !darwin || !cgo

package audio

import (
	"context"
	"errors"
)

func CoreAudioSupported() bool { return false }

func CoreAudioCaptureInfo(string) (opusVersion string, deviceFound bool) {
	return "", false
}

type CoreAudioCapture struct {
	Logger Logger
}

func NewCoreAudioCapture(logger Logger) *CoreAudioCapture {
	return &CoreAudioCapture{Logger: logger}
}

func (c *CoreAudioCapture) ActiveBackend() string { return "coreaudio" }

func (c *CoreAudioCapture) Start(context.Context, CaptureSpec) (<-chan error, error) {
	return nil, errors.New("coreaudio capture requires darwin with cgo")
}

func (c *CoreAudioCapture) Stop(context.Context) error { return nil }
