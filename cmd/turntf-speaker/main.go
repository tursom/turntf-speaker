package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tursom/turntf-speaker/internal/app"
	"github.com/tursom/turntf-speaker/internal/config"
	"github.com/tursom/turntf-speaker/internal/control"
	"github.com/tursom/turntf-speaker/internal/features/audio"
	"github.com/tursom/turntf-speaker/internal/features/media"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]
	var err error

	switch sub {
	case "run":
		err = cmdRun(args)
	case "toggle":
		err = cmdToggle(args)
	case "status":
		err = cmdStatus(args)
	case "stop":
		err = cmdStop(args)
	case "module":
		err = cmdModule(args)
	case "init-config":
		err = cmdInitConfig(args)
	case "config":
		err = cmdConfig(args)
	case "test-connection":
		err = cmdTestConnection(args)
	case "doctor":
		err = cmdDoctor(args)
	case "version", "-v", "--version":
		fmt.Printf("turntf-speaker %s\n", version)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`turntf-speaker - macOS system audio & extensible turntf companion daemon

Usage:
  turntf-speaker run [-c path/to/pc.yaml]       Run daemon in foreground
  turntf-speaker toggle [-c path/to/pc.yaml]    Start in background or stop safely
  turntf-speaker stop [-c path/to/pc.yaml]      Stop running background daemon
  turntf-speaker status [-c path] [--json]      Show current route, RTT, and module status
  turntf-speaker module <op> <id> [args...]     Control modules (enable/disable/action)
  turntf-speaker init-config [-c path] [--force] Create starter pc.yaml config
  turntf-speaker config <get|set> [-c path]     Read or update pc.yaml as JSON
  turntf-speaker test-connection [-c path] [--stdin] [--json] Test turntf cluster & LAN connectivity
  turntf-speaker doctor [-c path]               Verify ffmpeg, SwitchAudioSource, BlackHole 2ch
  turntf-speaker version                        Print version
`)
}

func resolveConfigPath(flagVal string) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return config.ExpandPath(flagVal), nil
	}
	if env := strings.TrimSpace(os.Getenv("TURNTF_SPEAKER_CONFIG")); env != "" {
		return config.ExpandPath(env), nil
	}
	return config.DefaultConfigPath()
}

func loadConfigForControl(flagVal string) (config.Config, string, error) {
	cfgPath, err := resolveConfigPath(flagVal)
	if err != nil {
		return config.Config{}, "", err
	}
	cfg, err := config.Load(cfgPath)
	if err == nil {
		return cfg, cfgPath, nil
	}
	// For status/stop when config isn't created yet, return defaults so socket/pid lookup still works.
	if errors.Is(err, os.ErrNotExist) {
		var def config.Config
		def.ApplyDefaults()
		return def, cfgPath, err
	}
	return config.Config{}, cfgPath, err
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfgPath, err := resolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	logger := app.NewLogRing(250, os.Stdout)
	bus, err := control.NewSignalingBus(cfg.Turntf, logger)
	if err != nil {
		return err
	}

	daemon := app.NewDaemon(cfg, cfgPath, bus, logger)
	audioMod := audio.NewModule(cfg, bus, logger, audio.Dependencies{
		OnFatal: func(err error) {
			daemon.NotifyFatal(err)
		},
	})
	if err := daemon.Register(audioMod); err != nil {
		return err
	}
	mediaMod := media.NewModule(cfg, bus, logger, media.Dependencies{})
	if err := daemon.Register(mediaMod); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Printf("starting turntf-speaker %s (config=%s)", version, cfgPath)
	return daemon.Run(ctx)
}

func cmdToggle(args []string) error {
	fs := flag.NewFlagSet("toggle", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, cfgPath, loadErr := loadConfigForControl(*cfgFlag)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if isRunning(ctx, cfg) {
		pid, err := app.StopRunningDaemon(ctx, cfg.Daemon.SocketPath, cfg.Daemon.PIDFile)
		if err != nil {
			return err
		}
		fmt.Printf("stopped turntf-speaker (pid=%d); original Mac audio output restored\n", pid)
		return nil
	}

	if loadErr != nil {
		return loadErr
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	pid, err := app.StartBackgroundDaemon(ctx, exe, cfgPath, cfg.Daemon.SocketPath, cfg.Daemon.LogFile)
	if err != nil {
		return err
	}
	fmt.Printf("started turntf-speaker in background (pid=%d, log=%s)\n", pid, cfg.Daemon.LogFile)
	return nil
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, _ := loadConfigForControl(*cfgFlag)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !isRunning(ctx, cfg) {
		fmt.Println("turntf-speaker is not running")
		return nil
	}
	pid, err := app.StopRunningDaemon(ctx, cfg.Daemon.SocketPath, cfg.Daemon.PIDFile)
	if err != nil {
		return err
	}
	fmt.Printf("stopped turntf-speaker (pid=%d)\n", pid)
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, cfgPath, _ := loadConfigForControl(*cfgFlag)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	snap, err := app.QueryStatus(ctx, cfg.Daemon.SocketPath, false)
	if err != nil {
		if *jsonOut {
			stopped := app.DaemonSnapshot{
				Running:    false,
				ConfigPath: cfgPath,
				SocketPath: cfg.Daemon.SocketPath,
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(stopped)
		}
		fmt.Println("status: STOPPED")
		return nil
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}

	fmt.Printf("status: RUNNING (pid=%d, uptime=%ds)\n", snap.PID, snap.UptimeSec)
	urlSummary := snap.Turntf.BaseURL
	if len(snap.Turntf.BaseURLs) > 1 {
		urlSummary = fmt.Sprintf("%s (cluster=%v)", snap.Turntf.BaseURL, snap.Turntf.BaseURLs)
	}
	fmt.Printf("turntf: connected=%v logins=%d url=%s peer=%d:%d/%s\n",
		snap.Turntf.Connected, snap.Turntf.LoginCount, urlSummary,
		snap.Turntf.PeerNodeID, snap.Turntf.PeerUserID, snap.Turntf.PeerRule)
	for _, mod := range snap.Modules {
		fmt.Printf("module[%s]: state=%s summary=%s\n", mod.ID, mod.State, mod.Summary)
		if mod.LastError != "" {
			fmt.Printf("  last_error: %s\n", mod.LastError)
		}
		if mod.ID == "audio" && mod.Details != nil {
			raw, _ := json.Marshal(mod.Details)
			var details audio.ModuleDetails
			if json.Unmarshal(raw, &details) == nil {
				rttText := "-"
				if details.Router.LastRTTMs != nil {
					rttText = fmt.Sprintf("%dms", *details.Router.LastRTTMs)
				}
				fmt.Printf("  route: mode=%s override=%s target=%s rtt=%s direct_pkts=%d relay_pkts=%d\n",
					details.Router.Mode, details.Router.Override, details.Router.Target, rttText,
					details.Router.DirectPackets, details.Router.RelayPackets)
				if details.PreviousDevice != "" {
					fmt.Printf("  audio_device: virtual=%q previous=%q active=%v\n",
						details.VirtualDevice, details.PreviousDevice, details.DeviceActive)
				}
			}
		}
		if mod.ID == "media" && mod.Details != nil {
			raw, _ := json.Marshal(mod.Details)
			var details media.ModuleDetails
			if json.Unmarshal(raw, &details) == nil {
				fmt.Printf("  media: backend=%s active=%v state=%s title=%q artist=%q app=%q\n",
					details.ActiveBackend, details.State.Active, details.State.PlaybackState,
					details.State.Title, details.State.Artist, details.State.App)
			}
		}
	}
	return nil
}

func cmdModule(args []string) error {
	fs := flag.NewFlagSet("module", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	modeFlag := fs.String("mode", "", "route mode param for set_route_mode")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) < 2 {
		return errors.New("usage: turntf-speaker module <enable|disable|action> <module_id> [action_name]")
	}
	op, modID := rest[0], rest[1]
	cfg, _, _ := loadConfigForControl(*cfgFlag)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := app.NewUnixHTTPClient(cfg.Daemon.SocketPath, 5*time.Second)
	switch op {
	case "enable", "disable":
		resp, err := client.Post(fmt.Sprintf("http://unix/v1/modules/%s/%s", modID, op), "application/json", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var out app.ActionResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if !out.OK {
			return errors.New(out.Error)
		}
		fmt.Printf("module %s %sd\n", modID, op)
		return nil
	case "action":
		if len(rest) < 3 {
			return errors.New("missing action name")
		}
		params := map[string]any{}
		if *modeFlag != "" {
			params["mode"] = *modeFlag
		}
		out, err := app.SendModuleAction(ctx, cfg.Daemon.SocketPath, modID, rest[2], params)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out.Result)
	default:
		return fmt.Errorf("unknown module operation %q", op)
	}
}

func cmdInitConfig(args []string) error {
	fs := flag.NewFlagSet("init-config", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "output config path")
	force := fs.Bool("force", false, "overwrite existing config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfgPath, err := resolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}
	if !*force {
		if _, err := os.Stat(cfgPath); err == nil {
			return fmt.Errorf("config already exists at %s (pass --force to overwrite)", cfgPath)
		}
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, []byte(starterConfigYAML), 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote starter config to %s\n", cfgPath)
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfgPath, _ := resolveConfigPath(*cfgFlag)
	fmt.Printf("config_path: %s\n", cfgPath)

	var cfg config.Config
	if loaded, err := config.Load(cfgPath); err != nil {
		fmt.Printf("[WARN] config load: %v\n", err)
		cfg.ApplyDefaults()
	} else {
		cfg = loaded
		fmt.Printf("[OK]   config valid (device=%q, peer=%d:%d/%s)\n",
			cfg.Audio.Device, cfg.Peer.ServerUser.NodeID, cfg.Peer.ServerUser.UserID, cfg.Peer.RemoteRule)
	}

	if audio.CoreAudioSupported() {
		opusVer, devFound := audio.CoreAudioCaptureInfo(cfg.Audio.Device)
		fmt.Printf("[OK]   coreaudio+libopus: %s (input_device_found=%v)\n", opusVer, devFound)
	} else {
		fmt.Printf("[WARN] coreaudio+libopus: unavailable in this build (will use ffmpeg)\n")
	}

	if p, err := exec.LookPath("ffmpeg"); err != nil {
		fmt.Printf("[WARN] ffmpeg not found in PATH (%v); only needed if coreaudio backend falls back\n", err)
	} else {
		fmt.Printf("[OK]   ffmpeg: %s\n", p)
	}

	sw := audio.SwitchAudioSourceSwitcher{BinaryPath: cfg.Audio.SwitchPath}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if devs, err := sw.ListOutputs(ctx); err != nil {
		fmt.Printf("[FAIL] SwitchAudioSource: %v\n", err)
	} else {
		fmt.Printf("[OK]   SwitchAudioSource outputs: %v\n", devs)
		foundVirtual := false
		for _, d := range devs {
			if d == cfg.Audio.Device {
				foundVirtual = true
				break
			}
		}
		if foundVirtual {
			fmt.Printf("[OK]   virtual audio device %q is present\n", cfg.Audio.Device)
		} else {
			fmt.Printf("[WARN] virtual audio device %q not found (install: brew install --cask blackhole-2ch && reboot)\n", cfg.Audio.Device)
		}
	}

	mcBackend := &media.MediaControlBackend{BinaryPath: cfg.Media.MediaControlPath}
	if p, err := mcBackend.ResolveBinary(); err != nil {
		fmt.Printf("[WARN] media-control not found in PATH or Homebrew (%v); AppleScript/HID fallback will be used (install: brew tap ungive/media-control && brew install media-control)\n", err)
	} else {
		fmt.Printf("[OK]   media-control: %s\n", p)
	}
	return nil
}

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: turntf-speaker config <get|set> [-c path]")
	}
	op := args[0]
	fs := flag.NewFlagSet("config "+op, flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cfgPath, err := resolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}

	switch op {
	case "get":
		cfg, exists, valErr, loadErr := config.LoadLenient(cfgPath)
		if loadErr != nil {
			return loadErr
		}
		payload := struct {
			Exists          bool          `json:"exists"`
			Path            string        `json:"path"`
			Valid           bool          `json:"valid"`
			ValidationError string        `json:"validation_error,omitempty"`
			Config          config.Config `json:"config"`
		}{
			Exists: exists,
			Path:   cfgPath,
			Valid:  valErr == nil,
			Config: cfg,
		}
		if valErr != nil {
			payload.ValidationError = valErr.Error()
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)

	case "set":
		var incoming config.Config
		if err := json.NewDecoder(os.Stdin).Decode(&incoming); err != nil {
			return fmt.Errorf("decode config JSON: %w", err)
		}
		savedPath, savedCfg, err := config.SaveFile(cfgPath, incoming)
		if err != nil {
			return err
		}
		payload := struct {
			OK     bool          `json:"ok"`
			Path   string        `json:"path"`
			Config config.Config `json:"config"`
		}{
			OK:     true,
			Path:   savedPath,
			Config: savedCfg,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)

	default:
		return fmt.Errorf("unknown config operation %q (expected get or set)", op)
	}
}

func cmdTestConnection(args []string) error {
	fs := flag.NewFlagSet("test-connection", flag.ContinueOnError)
	cfgFlag := fs.String("c", "", "path to pc.yaml config")
	fromStdin := fs.Bool("stdin", false, "read JSON config from stdin instead of file")
	jsonOut := fs.Bool("json", false, "output JSON report")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var cfg config.Config
	var err error
	if *fromStdin {
		if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
			return fmt.Errorf("decode config JSON: %w", err)
		}
	} else {
		cfgPath, err := resolveConfigPath(*cfgFlag)
		if err != nil {
			return err
		}
		cfg, err = config.Load(cfgPath)
		if err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	report, err := control.TestConnectivity(ctx, cfg, nil, nil)
	if err != nil {
		return err
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	fmt.Printf("connectivity: %s\n", report.Summary)
	for _, ep := range report.Endpoints {
		if ep.OK {
			fmt.Printf("  [OK]   %s (%dms, serving_node=%d, user=%d:%d)\n",
				ep.URL, ep.LatencyMs, ep.ServingNodeID, ep.UserNodeID, ep.UserID)
		} else {
			fmt.Printf("  [FAIL] %s [%s] (%dms): %s\n",
				ep.URL, ep.Status, ep.LatencyMs, ep.Error)
		}
	}
	for _, lan := range report.LANProbes {
		if lan.OK {
			fmt.Printf("  [LAN]  %s:%d RTT=%dms\n", lan.IP, lan.Port, lan.LatencyMs)
		} else {
			fmt.Printf("  [LAN]  %s:%d failed: %s\n", lan.IP, lan.Port, lan.Error)
		}
	}
	if !report.OK {
		return errors.New("all turntf cluster endpoints failed connectivity check")
	}
	return nil
}

func isRunning(ctx context.Context, cfg config.Config) bool {
	if _, err := app.QueryStatus(ctx, cfg.Daemon.SocketPath, false); err == nil {
		return true
	}
	_, alive := app.ReadAlivePID(cfg.Daemon.PIDFile)
	return alive
}

const starterConfigYAML = `audio:
  enabled: true
  backend: "auto"
  device: "BlackHole 2ch"
  bitrate: "96k"
  frame_duration_ms: 20
  buffer_frames: 256
  local_rtp_port: 15000
  local_rtcp_port: 15001
  relay_udp_port: 15002

media:
  enabled: true
  backend: "auto"

probe:
  interval: "2s"
  timeout: "300ms"
  direct_threshold_rtt: "80ms"
  up_success_count: 2
  down_fail_count: 3
  fallback_lan_ips: []

turntf:
  base_url:
    - "https://turntf.example.com"
  credentials:
    login_name: "mac-speaker-client"
    password:
      source: "plain"
      value: "replace-me"

peer:
  server_user:
    node_id: 4096
    user_id: 1036
  remote_rule: "audio"

daemon:
  state_dir: "~/.local/state/turntf-speaker"
`
