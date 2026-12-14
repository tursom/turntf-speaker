package control

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

func watchNetwork(ctx context.Context, onChange func()) {
	if onChange == nil {
		return
	}
	lastFP := networkFingerprint()
	evCh := platformNetworkEvents(ctx)

	pollInterval := 5 * time.Second
	if evCh == nil {
		pollInterval = 1 * time.Second
	}
	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()

	var debounce *time.Timer
	var debounceC <-chan time.Time
	stopDebounce := func() {
		if debounce != nil {
			debounce.Stop()
			debounce = nil
			debounceC = nil
		}
	}
	defer stopDebounce()

	scheduleCheck := func() {
		if debounce == nil {
			debounce = time.NewTimer(150 * time.Millisecond)
			debounceC = debounce.C
		} else {
			debounce.Reset(150 * time.Millisecond)
		}
	}

	checkAndNotify := func() {
		fp := networkFingerprint()
		if fp != lastFP {
			lastFP = fp
			onChange()
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-evCh:
			if !ok {
				evCh = nil
				pollTicker.Reset(1 * time.Second)
				continue
			}
			scheduleCheck()
		case <-debounceC:
			stopDebounce()
			checkAndNotify()
		case <-pollTicker.C:
			checkAndNotify()
		}
	}
}

func networkFingerprint() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var parts []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagRunning == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil || len(addrs) == 0 {
			continue
		}
		addrStrs := make([]string, 0, len(addrs))
		for _, a := range addrs {
			addrStrs = append(addrStrs, a.String())
		}
		sort.Strings(addrStrs)
		parts = append(parts, fmt.Sprintf("%s=%s", iface.Name, strings.Join(addrStrs, ",")))
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}
