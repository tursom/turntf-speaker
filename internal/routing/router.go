package routing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type RouteMode string

const (
	ModeRelay  RouteMode = "RELAY"
	ModeDirect RouteMode = "DIRECT"
)

type OverrideMode string

const (
	OverrideAuto        OverrideMode = "auto"
	OverrideForceRelay  OverrideMode = "force_relay"
	OverrideForceDirect OverrideMode = "force_direct"
)

// Logger logs route transitions and diagnostics.
type Logger interface {
	Printf(format string, args ...any)
}

// RelaySink forwards UDP payloads over the turntf relay channel.
type RelaySink interface {
	Send(payload []byte) error
}

// DirectSender sends UDP payloads to a resolved LAN endpoint.
type DirectSender interface {
	Write(payload []byte) (int, error)
	Close() error
}

// DirectDialer opens a DirectSender for ip:port.
type DirectDialer func(ip string, port int) (DirectSender, error)

// ProbeOutcome captures the result of one TA-PING round for a single candidate IP.
type ProbeOutcome struct {
	IP  string
	RTT time.Duration
	Err error
}

// CandidateSnapshot describes probe state for a candidate LAN IP.
type CandidateSnapshot struct {
	IP                 string `json:"ip"`
	Source             string `json:"source"`
	LastRTTMs          *int64 `json:"last_rtt_ms,omitempty"`
	ConsecutiveSuccess int    `json:"consecutive_success"`
	ConsecutiveFail    int    `json:"consecutive_fail"`
	LastError          string `json:"last_error,omitempty"`
	LastProbedAt       string `json:"last_probed_at,omitempty"`
}

// TransitionEvent describes a RELAY <-> DIRECT path switch.
type TransitionEvent struct {
	From      RouteMode `json:"from"`
	To        RouteMode `json:"to"`
	Target    string    `json:"target"`
	RTTMs     *int64    `json:"rtt_ms,omitempty"`
	Reason    string    `json:"reason"`
	Timestamp time.Time `json:"timestamp"`
}

// Snapshot is a thread-safe point-in-time view of the router state.
type Snapshot struct {
	Mode              RouteMode           `json:"mode"`
	Override          OverrideMode        `json:"override"`
	Target            string              `json:"target"`
	ActiveIP          string              `json:"active_ip,omitempty"`
	AudioUDPPort      int                 `json:"audio_udp_port"`
	ProbeUDPPort      int                 `json:"probe_udp_port"`
	LastRTTMs         *int64              `json:"last_rtt_ms,omitempty"`
	DirectPackets     uint64              `json:"direct_packets"`
	RelayPackets      uint64              `json:"relay_packets"`
	DroppedPackets    uint64              `json:"dropped_packets"`
	Transitions       uint64              `json:"transitions"`
	LastTransition    *TransitionEvent    `json:"last_transition,omitempty"`
	Candidates        []CandidateSnapshot `json:"candidates"`
	FallbackLANIPs    []string            `json:"fallback_lan_ips,omitempty"`
	DynamicLANIPCount int                 `json:"dynamic_lan_ip_count"`
}

type RouterConfig struct {
	DirectThresholdRTT time.Duration
	UpSuccessCount     int
	DownFailCount      int
	DefaultAudioPort   int
	DefaultProbePort   int
	FallbackLANIPs     []string
	RelayTargetLabel   string
	Prober             Prober
	DialDirect         DirectDialer
	Logger             Logger
	OnTransition       func(TransitionEvent)
}

type candidateState struct {
	ip             string
	fromDynamic    bool
	fromFallback   bool
	upSuccess      int
	downFail       int
	lastRTT        time.Duration
	hasRTT         bool
	lastErr        string
	lastProbedAt   time.Time
}

type activeRoute struct {
	mode   RouteMode
	ip     string
	port   int
	target string
	sender DirectSender
}

// ProbeHint summarizes router state for adaptive probe and discovery scheduling.
type ProbeHint struct {
	Mode          RouteMode
	Override      OverrideMode
	HasCandidates bool
	WarmingUp     bool
	ActiveFailing bool
}

// Router maintains the RELAY <-> DIRECT state machine and atomically switches
// outgoing UDP destination without restarting upstream ffmpeg.
type Router struct {
	cfg   RouterConfig
	relay RelaySink

	route   atomic.Pointer[activeRoute]
	probeMu sync.Mutex

	mu                sync.Mutex
	mode              RouteMode
	override          OverrideMode
	activeIP          string
	audioPort         int
	probePort         int
	candidates        map[string]*candidateState
	fallbackSet       map[string]struct{}
	dynamicOrder      []string
	directWriteErrs   atomic.Int32
	lastRTT           time.Duration
	hasLastRTT        bool
	lastTransition    *TransitionEvent
	probeSeq          atomic.Uint64
	directPackets     atomic.Uint64
	relayPackets      atomic.Uint64
	droppedPackets    atomic.Uint64
	transitionCounter atomic.Uint64
}

func NewRouter(cfg RouterConfig, relay RelaySink) *Router {
	if cfg.DirectThresholdRTT <= 0 {
		cfg.DirectThresholdRTT = 80 * time.Millisecond
	}
	if cfg.UpSuccessCount <= 0 {
		cfg.UpSuccessCount = 2
	}
	if cfg.DownFailCount <= 0 {
		cfg.DownFailCount = 3
	}
	if cfg.DefaultAudioPort <= 0 {
		cfg.DefaultAudioPort = 5000
	}
	if cfg.DefaultProbePort <= 0 {
		cfg.DefaultProbePort = 5002
	}
	if cfg.RelayTargetLabel == "" {
		cfg.RelayTargetLabel = "turntf-relay"
	}
	if cfg.Prober == nil {
		cfg.Prober = UDPProber{}
	}
	if cfg.DialDirect == nil {
		cfg.DialDirect = defaultDirectDialer
	}

	r := &Router{
		cfg:         cfg,
		relay:       relay,
		mode:        ModeRelay,
		override:    OverrideAuto,
		audioPort:   cfg.DefaultAudioPort,
		probePort:   cfg.DefaultProbePort,
		candidates:  make(map[string]*candidateState),
		fallbackSet: make(map[string]struct{}),
	}

	for _, raw := range cfg.FallbackLANIPs {
		if ip := normalizeIP(raw); ip != "" {
			r.fallbackSet[ip] = struct{}{}
			r.candidates[ip] = &candidateState{ip: ip, fromFallback: true}
		}
	}

	r.route.Store(&activeRoute{
		mode:   ModeRelay,
		target: cfg.RelayTargetLabel,
	})
	return r
}

func defaultDirectDialer(ip string, port int) (DirectSender, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil, err
	}
	network := "udp4"
	if addr.Is6() {
		network = "udp6"
	}
	return net.DialUDP(network, nil, &net.UDPAddr{
		IP:   addr.AsSlice(),
		Port: port,
		Zone: addr.Zone(),
	})
}

// Use the source of the actual RTP socket, not an unrelated VPN or Wi-Fi address.
func (r *Router) DirectSourceIP() string {
	rt := r.route.Load()
	if rt == nil || rt.mode != ModeDirect {
		return ""
	}
	conn, ok := rt.sender.(interface{ LocalAddr() net.Addr })
	if !ok {
		return ""
	}
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr == nil {
		return ""
	}
	ip := addr.AddrPort().Addr().Unmap()
	if !ip.Is4() || !ip.IsPrivate() {
		return ""
	}
	return ip.String()
}

// ForwardPacket forwards one RTP/UDP packet to the currently selected route (DIRECT or RELAY).
// If DIRECT write fails with a network unreachable error, it immediately downgrades to RELAY
// and sends the packet over RELAY so audio keeps flowing without restarting ffmpeg.
func (r *Router) ForwardPacket(payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	rt := r.route.Load()
	if rt != nil && rt.mode == ModeDirect && rt.sender != nil {
		_, err := rt.sender.Write(payload)
		if err == nil {
			r.directPackets.Add(1)
			r.resetDirectWriteErrs()
			return nil
		}
		if r.handleDirectWriteError(rt.ip, err) {
			// Immediately re-send through relay on downgrade.
			return r.sendViaRelay(payload)
		}
		r.droppedPackets.Add(1)
		return err
	}
	return r.sendViaRelay(payload)
}

func (r *Router) sendViaRelay(payload []byte) error {
	if r.relay == nil {
		r.droppedPackets.Add(1)
		return errors.New("relay sink is nil")
	}
	if err := r.relay.Send(payload); err != nil {
		r.droppedPackets.Add(1)
		return err
	}
	r.relayPackets.Add(1)
	return nil
}

func (r *Router) resetDirectWriteErrs() {
	if r.directWriteErrs.Load() != 0 {
		r.directWriteErrs.Store(0)
	}
}

func (r *Router) handleDirectWriteError(ip string, err error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode != ModeDirect || r.activeIP != ip || r.override == OverrideForceDirect {
		return false
	}
	errs := r.directWriteErrs.Add(1)
	if isUnreachableNetErr(err) || errs >= 2 {
		r.switchToRelayLocked(fmt.Sprintf("direct UDP write error to %s: %v", ip, err))
		return true
	}
	return false
}

func isUnreachableNetErr(err error) bool {
	return errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETDOWN) ||
		errors.Is(err, syscall.EHOSTDOWN) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

// UpdateCandidates updates dynamic LAN candidate IPs and ports from audio_lan_info.
func (r *Router) UpdateCandidates(lanIPs []string, audioPort, probePort int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	wasActiveDynamic := false
	if r.activeIP != "" {
		if st, ok := r.candidates[r.activeIP]; ok {
			wasActiveDynamic = st.fromDynamic
		}
	}

	if audioPort > 0 && audioPort <= 65535 {
		r.audioPort = audioPort
	}
	if probePort > 0 && probePort <= 65535 {
		r.probePort = probePort
	}

	seen := make(map[string]struct{}, len(lanIPs))
	var nextDynamic []string
	for _, raw := range lanIPs {
		ip := normalizeIP(raw)
		if ip == "" {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		nextDynamic = append(nextDynamic, ip)

		if st, ok := r.candidates[ip]; ok {
			st.fromDynamic = true
		} else {
			r.candidates[ip] = &candidateState{ip: ip, fromDynamic: true}
		}
	}
	r.dynamicOrder = nextDynamic

	for ip, st := range r.candidates {
		if _, ok := seen[ip]; !ok {
			wasDyn := st.fromDynamic
			st.fromDynamic = false
			if !st.fromFallback {
				delete(r.candidates, ip)
			} else if wasDyn {
				// Clear stale RTT/success history when a fallback IP drops out of dynamic audio_lan_info.
				st.upSuccess = 0
				st.hasRTT = false
			}
		}
	}

	// If currently DIRECT to an IP that disappeared from candidates (or was previously
	// advertised in dynamic audio_lan_info and dropped from it), downgrade immediately.
	if r.mode == ModeDirect && r.activeIP != "" {
		_, inDynamic := seen[r.activeIP]
		if _, stillPresent := r.candidates[r.activeIP]; (!stillPresent || (wasActiveDynamic && !inDynamic)) && r.override == OverrideAuto {
			reason := fmt.Sprintf("active direct IP %s removed from candidates", r.activeIP)
			if stillPresent {
				reason = fmt.Sprintf("active direct IP %s removed from dynamic audio_lan_info", r.activeIP)
			}
			r.switchToRelayLocked(reason)
		} else if rt := r.route.Load(); rt != nil && rt.mode == ModeDirect && rt.port != r.audioPort {
			// Port changed while keeping IP; re-dial cleanly.
			_ = r.switchToDirectLocked(r.activeIP, r.lastRTT, "audio_udp_port updated")
		}
	}
}

// SetOverride allows UI or CLI to pin RELAY, pin DIRECT, or restore automatic switching.
func (r *Router) SetOverride(mode OverrideMode) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch mode {
	case OverrideAuto, OverrideForceRelay, OverrideForceDirect:
	default:
		return fmt.Errorf("invalid override mode %q", mode)
	}
	r.override = mode
	switch mode {
	case OverrideForceRelay:
		if r.mode != ModeRelay {
			r.switchToRelayLocked("manual override: force_relay")
		}
	case OverrideForceDirect:
		bestIP, bestRTT := r.pickBestReachableLocked(false)
		if bestIP == "" {
			// Pick first candidate IP if none probed yet.
			for _, ip := range r.sortedCandidateIPsLocked() {
				bestIP = ip
				break
			}
		}
		if bestIP == "" {
			return errors.New("no candidate LAN IP available for force_direct")
		}
		if err := r.switchToDirectLocked(bestIP, bestRTT, "manual override: force_direct"); err != nil {
			return err
		}
	case OverrideAuto:
		// Re-evaluate on next probe round; if currently forced direct with no recent successes, keep until probes fail.
	}
	return nil
}

// RefreshDirect re-dials the active DIRECT UDP socket so it binds to the current
// local interface/IP after a Wi-Fi or route change.
func (r *Router) RefreshDirect() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.mode != ModeDirect || r.activeIP == "" {
		return
	}
	if err := r.switchToDirectLocked(r.activeIP, r.lastRTT, "local network changed"); err != nil && r.override == OverrideAuto {
		r.switchToRelayLocked(fmt.Sprintf("re-dial direct %s failed after network change: %v", r.activeIP, err))
	}
}

// ProbeHint returns a lightweight snapshot of routing state for adaptive probe scheduling.
func (r *Router) ProbeHint() ProbeHint {
	r.mu.Lock()
	defer r.mu.Unlock()

	hint := ProbeHint{
		Mode:          r.mode,
		Override:      r.override,
		HasCandidates: len(r.candidates) > 0,
	}
	if r.mode == ModeDirect && r.activeIP != "" {
		if st, ok := r.candidates[r.activeIP]; ok && st.downFail > 0 {
			hint.ActiveFailing = true
		}
	} else if r.mode == ModeRelay {
		for _, st := range r.candidates {
			if st.upSuccess > 0 && st.upSuccess < r.cfg.UpSuccessCount {
				hint.WarmingUp = true
				break
			}
		}
	}
	return hint
}

// ProbeOnce probes all current candidate IPs concurrently and applies hysteresis transitions.
func (r *Router) ProbeOnce(ctx context.Context, timeout time.Duration) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()

	r.mu.Lock()
	ips := r.sortedCandidateIPsLocked()
	probePort := r.probePort
	r.mu.Unlock()

	r.probeIPsLocked(ctx, ips, probePort, timeout)
}

// ProbeActive probes only the currently active DIRECT IP to detect network loss quickly
// without waiting on unreachable fallback candidates.
func (r *Router) ProbeActive(ctx context.Context, timeout time.Duration) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()

	r.mu.Lock()
	mode := r.mode
	activeIP := r.activeIP
	probePort := r.probePort
	r.mu.Unlock()

	if mode != ModeDirect || activeIP == "" {
		return
	}
	r.probeIPsLocked(ctx, []string{activeIP}, probePort, timeout)
}

func (r *Router) probeIPsLocked(ctx context.Context, ips []string, probePort int, timeout time.Duration) {
	if len(ips) == 0 {
		return
	}

	seq := r.probeSeq.Add(1)
	outcomes := make([]ProbeOutcome, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(idx int, targetIP string) {
			defer wg.Done()
			rtt, err := r.cfg.Prober.Probe(ctx, targetIP, probePort, seq, timeout)
			outcomes[idx] = ProbeOutcome{IP: targetIP, RTT: rtt, Err: err}
		}(i, ip)
	}
	wg.Wait()

	r.EvaluateProbeRound(outcomes)
}

// EvaluateProbeRound applies one round of probe outcomes to the hysteresis state machine.
// Exposed for deterministic unit testing without real sockets.
func (r *Router) EvaluateProbeRound(outcomes []ProbeOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	roundSuccess := make(map[string]struct{}, len(outcomes))
	for _, out := range outcomes {
		st, ok := r.candidates[out.IP]
		if !ok {
			continue
		}
		st.lastProbedAt = now
		if out.Err != nil {
			st.upSuccess = 0
			st.downFail++
			st.lastErr = out.Err.Error()
			continue
		}

		st.hasRTT = true
		st.lastRTT = out.RTT
		st.lastErr = ""
		st.downFail = 0
		if out.RTT < r.cfg.DirectThresholdRTT {
			st.upSuccess++
			roundSuccess[out.IP] = struct{}{}
		} else {
			st.upSuccess = 0
		}
	}

	if r.override == OverrideForceRelay {
		if r.mode != ModeRelay {
			r.switchToRelayLocked("override force_relay")
		}
		return
	}

	if r.mode == ModeRelay {
		if r.override == OverrideForceDirect {
			if bestIP, bestRTT := r.pickBestReachableLocked(false); bestIP != "" {
				_ = r.switchToDirectLocked(bestIP, bestRTT, "override force_direct")
			}
			return
		}
		bestIP, bestRTT := r.pickBestQualifiedLocked()
		if bestIP != "" {
			reason := fmt.Sprintf("probe succeeded %d consecutive rounds with RTT=%s (<%s)",
				r.candidates[bestIP].upSuccess, bestRTT.Round(time.Microsecond), r.cfg.DirectThresholdRTT)
			_ = r.switchToDirectLocked(bestIP, bestRTT, reason)
		}
		return
	}

	// Currently DIRECT
	active, ok := r.candidates[r.activeIP]
	if ok && active.hasRTT && active.downFail == 0 {
		r.lastRTT = active.lastRTT
		r.hasLastRTT = true
	}

	if r.override == OverrideForceDirect {
		return
	}

	if !ok {
		if bestIP, bestRTT := r.pickBestQualifiedLocked(); bestIP != "" {
			if _, fresh := roundSuccess[bestIP]; fresh {
				reason := fmt.Sprintf("active direct IP %s removed; switching directly to %s", r.activeIP, bestIP)
				if err := r.switchToDirectLocked(bestIP, bestRTT, reason); err == nil {
					return
				}
			}
		}
		r.switchToRelayLocked(fmt.Sprintf("active direct IP %s no longer in candidate list", r.activeIP))
		return
	}

	if active.downFail >= r.cfg.DownFailCount {
		if bestIP, bestRTT := r.pickBestQualifiedLocked(); bestIP != "" && bestIP != r.activeIP {
			if _, fresh := roundSuccess[bestIP]; fresh {
				reason := fmt.Sprintf("direct IP %s failed %d consecutive probes (%s); switching directly to %s",
					active.ip, active.downFail, active.lastErr, bestIP)
				if err := r.switchToDirectLocked(bestIP, bestRTT, reason); err == nil {
					return
				}
			}
		}
		reason := fmt.Sprintf("direct IP %s failed %d consecutive probes (%s)", active.ip, active.downFail, active.lastErr)
		r.switchToRelayLocked(reason)
	}
}

func (r *Router) pickBestQualifiedLocked() (string, time.Duration) {
	var bestIP string
	var bestRTT time.Duration
	for _, ip := range r.sortedCandidateIPsLocked() {
		st := r.candidates[ip]
		if st.upSuccess >= r.cfg.UpSuccessCount && st.hasRTT && st.lastRTT < r.cfg.DirectThresholdRTT {
			if bestIP == "" || st.lastRTT < bestRTT {
				bestIP = ip
				bestRTT = st.lastRTT
			}
		}
	}
	return bestIP, bestRTT
}

func (r *Router) pickBestReachableLocked(requireThreshold bool) (string, time.Duration) {
	var bestIP string
	var bestRTT time.Duration
	for _, ip := range r.sortedCandidateIPsLocked() {
		st := r.candidates[ip]
		if !st.hasRTT || st.downFail > 0 {
			continue
		}
		if requireThreshold && st.lastRTT >= r.cfg.DirectThresholdRTT {
			continue
		}
		if bestIP == "" || st.lastRTT < bestRTT {
			bestIP = ip
			bestRTT = st.lastRTT
		}
	}
	return bestIP, bestRTT
}

func (r *Router) switchToDirectLocked(ip string, rtt time.Duration, reason string) error {
	sender, err := r.cfg.DialDirect(ip, r.audioPort)
	if err != nil {
		if r.cfg.Logger != nil {
			r.cfg.Logger.Printf("dial direct %s:%d failed: %v", ip, r.audioPort, err)
		}
		return err
	}

	prevMode := r.mode
	prevRoute := r.route.Load()
	target := net.JoinHostPort(ip, fmt.Sprintf("%d", r.audioPort))

	r.route.Store(&activeRoute{
		mode:   ModeDirect,
		ip:     ip,
		port:   r.audioPort,
		target: target,
		sender: sender,
	})
	if prevRoute != nil && prevRoute.sender != nil {
		_ = prevRoute.sender.Close()
	}

	r.mode = ModeDirect
	r.activeIP = ip
	r.directWriteErrs.Store(0)
	if rtt > 0 {
		r.lastRTT = rtt
		r.hasLastRTT = true
	}

	if prevMode != ModeDirect || (prevRoute != nil && prevRoute.target != target) {
		r.recordTransitionLocked(prevMode, ModeDirect, target, rtt, rtt > 0, reason)
	}
	return nil
}

func (r *Router) switchToRelayLocked(reason string) {
	prevMode := r.mode
	prevIP := r.activeIP
	prevRoute := r.route.Load()

	r.route.Store(&activeRoute{
		mode:   ModeRelay,
		target: r.cfg.RelayTargetLabel,
	})
	if prevRoute != nil && prevRoute.sender != nil {
		_ = prevRoute.sender.Close()
	}

	if prevIP != "" {
		if st, ok := r.candidates[prevIP]; ok {
			st.upSuccess = 0
		}
	}

	r.mode = ModeRelay
	r.activeIP = ""
	r.directWriteErrs.Store(0)
	r.hasLastRTT = false

	if prevMode != ModeRelay {
		r.recordTransitionLocked(prevMode, ModeRelay, r.cfg.RelayTargetLabel, 0, false, reason)
	}
}

func (r *Router) recordTransitionLocked(from, to RouteMode, target string, rtt time.Duration, hasRTT bool, reason string) {
	var rttMsPtr *int64
	if hasRTT {
		ms := rtt.Milliseconds()
		rttMsPtr = &ms
	}
	ev := TransitionEvent{
		From:      from,
		To:        to,
		Target:    target,
		RTTMs:     rttMsPtr,
		Reason:    reason,
		Timestamp: time.Now(),
	}
	r.lastTransition = &ev
	r.transitionCounter.Add(1)

	if r.cfg.Logger != nil {
		if hasRTT {
			r.cfg.Logger.Printf("route switch %s -> %s target=%s rtt=%s reason=%s", from, to, target, rtt.Round(time.Microsecond), reason)
		} else {
			r.cfg.Logger.Printf("route switch %s -> %s target=%s reason=%s", from, to, target, reason)
		}
	}
	if r.cfg.OnTransition != nil {
		go r.cfg.OnTransition(ev)
	}
}

func (r *Router) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev := r.route.Swap(&activeRoute{mode: ModeRelay, target: r.cfg.RelayTargetLabel}); prev != nil && prev.sender != nil {
		_ = prev.sender.Close()
	}
}

func (r *Router) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()

	rt := r.route.Load()
	target := r.cfg.RelayTargetLabel
	if rt != nil && rt.target != "" {
		target = rt.target
	}

	var rttMs *int64
	if r.hasLastRTT {
		v := r.lastRTT.Milliseconds()
		rttMs = &v
	}

	candidates := make([]CandidateSnapshot, 0, len(r.candidates))
	for _, ip := range r.sortedCandidateIPsLocked() {
		st := r.candidates[ip]
		src := "dynamic"
		if st.fromDynamic && st.fromFallback {
			src = "dynamic+fallback"
		} else if st.fromFallback {
			src = "fallback"
		}
		var candRTT *int64
		if st.hasRTT {
			v := st.lastRTT.Milliseconds()
			candRTT = &v
		}
		var probedAt string
		if !st.lastProbedAt.IsZero() {
			probedAt = st.lastProbedAt.Format(time.RFC3339)
		}
		candidates = append(candidates, CandidateSnapshot{
			IP:                 st.ip,
			Source:             src,
			LastRTTMs:          candRTT,
			ConsecutiveSuccess: st.upSuccess,
			ConsecutiveFail:    st.downFail,
			LastError:          st.lastErr,
			LastProbedAt:       probedAt,
		})
	}

	var lastTransCopy *TransitionEvent
	if r.lastTransition != nil {
		cp := *r.lastTransition
		lastTransCopy = &cp
	}

	fallbacks := make([]string, 0, len(r.fallbackSet))
	for ip := range r.fallbackSet {
		fallbacks = append(fallbacks, ip)
	}
	sort.Strings(fallbacks)

	return Snapshot{
		Mode:              r.mode,
		Override:          r.override,
		Target:            target,
		ActiveIP:          r.activeIP,
		AudioUDPPort:      r.audioPort,
		ProbeUDPPort:      r.probePort,
		LastRTTMs:         rttMs,
		DirectPackets:     r.directPackets.Load(),
		RelayPackets:      r.relayPackets.Load(),
		DroppedPackets:    r.droppedPackets.Load(),
		Transitions:       r.transitionCounter.Load(),
		LastTransition:    lastTransCopy,
		Candidates:        candidates,
		FallbackLANIPs:    fallbacks,
		DynamicLANIPCount: len(r.dynamicOrder),
	}
}

func (r *Router) sortedCandidateIPsLocked() []string {
	ips := make([]string, 0, len(r.candidates))
	for ip := range r.candidates {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	return ips
}

func normalizeIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}
