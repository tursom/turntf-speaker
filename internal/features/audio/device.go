package audio

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// DeviceSwitcher abstracts macOS output audio device inspection and switching.
type DeviceSwitcher interface {
	CurrentOutput(ctx context.Context) (string, error)
	ListOutputs(ctx context.Context) ([]string, error)
	SetOutput(ctx context.Context, name string) error
}

// SwitchAudioSourceSwitcher invokes `SwitchAudioSource` from switchaudio-osx.
type SwitchAudioSourceSwitcher struct {
	BinaryPath string
}

func (s SwitchAudioSourceSwitcher) bin() string {
	if strings.TrimSpace(s.BinaryPath) != "" {
		return s.BinaryPath
	}
	if p, err := exec.LookPath("SwitchAudioSource"); err == nil {
		return p
	}
	if _, err := os.Stat("/opt/homebrew/bin/SwitchAudioSource"); err == nil {
		return "/opt/homebrew/bin/SwitchAudioSource"
	}
	return "SwitchAudioSource"
}

func (s SwitchAudioSourceSwitcher) CurrentOutput(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, s.bin(), "-c", "-t", "output").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("SwitchAudioSource -c -t output: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return "", errors.New("SwitchAudioSource returned empty current output device")
	}
	return name, nil
}

func (s SwitchAudioSourceSwitcher) ListOutputs(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, s.bin(), "-a", "-t", "output").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("SwitchAudioSource -a -t output: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var devices []string
	for _, line := range strings.Split(string(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			devices = append(devices, trimmed)
		}
	}
	return devices, nil
}

func (s SwitchAudioSourceSwitcher) SetOutput(ctx context.Context, name string) error {
	out, err := exec.CommandContext(ctx, s.bin(), "-t", "output", "-s", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("SwitchAudioSource -t output -s %q: %w (%s)", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// DeviceManager guarantees switching to the virtual audio device on start and safely
// restoring the user's original output device (or built-in speakers fallback) on stop.
type DeviceManager struct {
	switcher      DeviceSwitcher
	virtualDevice string
	stateFile     string
	logger        Logger

	mu             sync.Mutex
	previousDevice string
	switched       bool
	restoredTo     string
}

func NewDeviceManager(switcher DeviceSwitcher, virtualDevice, stateDir string, logger Logger) *DeviceManager {
	var stateFile string
	if stateDir != "" {
		stateFile = filepath.Join(stateDir, "saved-audio-device.txt")
	}
	return &DeviceManager{
		switcher:      switcher,
		virtualDevice: virtualDevice,
		stateFile:     stateFile,
		logger:        logger,
	}
}

func (m *DeviceManager) SwitchToVirtual(ctx context.Context) (previous string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.switched {
		return m.previousDevice, nil
	}
	current, err := m.switcher.CurrentOutput(ctx)
	if err != nil {
		return "", err
	}

	prev := current
	// Recover saved original device if a previous run died ungracefully while still on virtualDevice.
	if current == m.virtualDevice && m.stateFile != "" {
		if saved, readErr := os.ReadFile(m.stateFile); readErr == nil {
			if candidate := strings.TrimSpace(string(saved)); candidate != "" && candidate != m.virtualDevice {
				prev = candidate
			}
		}
	}

	if m.stateFile != "" && prev != m.virtualDevice {
		_ = os.MkdirAll(filepath.Dir(m.stateFile), 0o755)
		_ = os.WriteFile(m.stateFile, []byte(prev+"\n"), 0o644)
	}

	if current != m.virtualDevice {
		if err := m.switcher.SetOutput(ctx, m.virtualDevice); err != nil {
			if prev != m.virtualDevice && m.stateFile != "" {
				_ = os.Remove(m.stateFile)
			}
			return "", err
		}
	}

	m.previousDevice = prev
	m.switched = true
	m.restoredTo = ""
	if m.logger != nil {
		m.logger.Printf("audio output switched: %q -> %q", prev, m.virtualDevice)
	}
	return prev, nil
}

// Restore restores the previously active output device (or falls back to built-in speakers).
// Safe and idempotent across multiple callers (defer, signal handler, ffmpeg crash).
func (m *DeviceManager) Restore(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.switched {
		return nil
	}

	target := m.previousDevice
	var restoreErr error
	if target != "" && target != m.virtualDevice {
		restoreErr = m.switcher.SetOutput(ctx, target)
		if restoreErr == nil {
			m.finishRestoreLocked(target)
			return nil
		}
		if m.logger != nil {
			m.logger.Printf("restore original audio device %q failed (%v); trying built-in speaker fallback", target, restoreErr)
		}
	}

	// Fallback to built-in speaker if original device (e.g. Bluetooth headphones) is unavailable.
	devices, listErr := m.switcher.ListOutputs(ctx)
	if listErr != nil {
		if restoreErr != nil {
			return fmt.Errorf("restore %q (%v) and list outputs (%v)", target, restoreErr, listErr)
		}
		return listErr
	}

	fallback := pickBuiltinSpeakerFallback(devices, m.virtualDevice)
	if fallback == "" {
		if restoreErr != nil {
			return restoreErr
		}
		return errors.New("no fallback output audio device available")
	}
	if err := m.switcher.SetOutput(ctx, fallback); err != nil {
		return err
	}
	m.finishRestoreLocked(fallback)
	return nil
}

func (m *DeviceManager) finishRestoreLocked(restored string) {
	m.switched = false
	m.restoredTo = restored
	if m.stateFile != "" {
		_ = os.Remove(m.stateFile)
	}
	if m.logger != nil {
		m.logger.Printf("audio output restored to %q", restored)
	}
}

func (m *DeviceManager) Info() (previous string, active bool, restoredTo string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.previousDevice, m.switched, m.restoredTo
}

func pickBuiltinSpeakerFallback(devices []string, virtualDevice string) string {
	preferredTokens := []string{"macbook", "built-in", "speakers", "internal", "扬声器"}
	for _, token := range preferredTokens {
		for _, dev := range devices {
			if dev == virtualDevice {
				continue
			}
			if strings.Contains(strings.ToLower(dev), token) {
				return dev
			}
		}
	}
	for _, dev := range devices {
		if dev != virtualDevice && strings.TrimSpace(dev) != "" {
			return dev
		}
	}
	return ""
}
