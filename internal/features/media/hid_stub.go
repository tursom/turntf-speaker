//go:build !darwin || !cgo

package media

import "fmt"

type SystemHIDBackend struct{}

func (SystemHIDBackend) SendMediaKey(key MediaKey) error {
	return fmt.Errorf("HID media key %q is only supported on macOS with cgo", key)
}
