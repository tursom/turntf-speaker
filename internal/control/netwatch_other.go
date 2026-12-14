//go:build !darwin

package control

import "context"

func platformNetworkEvents(context.Context) <-chan struct{} {
	return nil
}
