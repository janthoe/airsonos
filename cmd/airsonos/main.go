package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"airsonos/internal/bridge"
	"airsonos/internal/codec/ffmpeg"
	"airsonos/internal/config"
	"airsonos/internal/sonos"
	"airsonos/internal/telemetry"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("airsonos", flag.ContinueOnError)
	var (
		bindFlag        = fs.String("b", "", "network interface or IPv4 address (optional :port)")
		portsFlag       = fs.String("a", "", "inbound port and range <port>[:<count>] for RTP and HTTP")
		protocolFlag    = fs.String("p", "", "airplay protocol: airplay2 | airplay1 (default airplay2)")
		iconFlag        = fs.String("icon", "", "AirPlay 2 picker icon: speaker | homepod | airplay (default speaker)")
		ffmpegFlag      = fs.String("ffmpeg", "", "path to ffmpeg binary (default: ffmpeg on PATH)")
		metricsAddrFlag = fs.String("metrics-addr", "", "HTTP address for Prometheus /metrics and /healthz (default :9490, \"off\" to disable)")
		healthCheckFlag = fs.Bool("healthcheck", false, "probe the running /healthz endpoint and exit 0 if healthy")
		codecFlag       = fs.String("c", "", "audio codec: flac | wav")
		streamTypeFlag  = fs.String("S", "", "how Sonos presents the stream: broadcast | track")
		cfgPathFlag     = fs.String("x", "./config.yaml", "read config from YAML file")
		discoverPath    = fs.String("i", "", "discover Sonos S2 players, save YAML config, and exit")
		autoSaveFlag    = fs.Bool("I", false, "auto save config on network scan")
		latencyFlag     = fs.String("l", "", "RTP and HTTP latency <[rtp][:http][:f]> (ms)")
		driftFlag       = fs.Bool("r", false, "let timing reference drift (no frame insert/drop)")
		maxVolFlag      = fs.Int("v", -1, "maximum volume (0..100)")
		nameFmtFlag     = fs.String("N", "%s+", "transform AirPlay speaker name (%s = room/friendly name)")
		logFlag         = fs.String("d", "", "set log level: error|warn|info|debug (or all=<level>)")
		logFileFlag     = fs.String("f", "", "write logs to file")
		maxPlayersFlag  = fs.Int("u", -1, "maximum Sonos S2 players")
		nonInteractive  = fs.Bool("Z", false, "non-interactive mode")
		noFlushFlag     = fs.Bool("noflush", false, "ignore AirPlay FLUSH command")
		showHelp        = fs.Bool("h", false, "show help")
	)

	// Allow GNU-style --noflush and --ffmpeg alongside single-dash flags.
	normalized := make([]string, 0, len(args))
	for _, a := range args {
		switch {
		case a == "--noflush":
			normalized = append(normalized, "-noflush")
		case a == "--ffmpeg":
			normalized = append(normalized, "-ffmpeg")
		case strings.HasPrefix(a, "--ffmpeg="):
			normalized = append(normalized, "-ffmpeg="+strings.TrimPrefix(a, "--ffmpeg="))
		case a == "--icon":
			normalized = append(normalized, "-icon")
		case strings.HasPrefix(a, "--icon="):
			normalized = append(normalized, "-icon="+strings.TrimPrefix(a, "--icon="))
		case a == "--metrics-addr":
			normalized = append(normalized, "-metrics-addr")
		case strings.HasPrefix(a, "--metrics-addr="):
			normalized = append(normalized, "-metrics-addr="+strings.TrimPrefix(a, "--metrics-addr="))
		case a == "--healthcheck":
			normalized = append(normalized, "-healthcheck")
		default:
			normalized = append(normalized, a)
		}
	}

	if err := fs.Parse(normalized); err != nil {
		return 1
	}
	if *showHelp {
		fmt.Printf("airsonos %s\nUsage: airsonos [options]\n", version)
		fs.PrintDefaults()
		return 0
	}

	cfg, found, err := config.Load(*cfgPathFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading config: %v\n", err)
		return 1
	}

	if *bindFlag != "" {
		cfg.Binding = *bindFlag
	}
	if *portsFlag != "" {
		cfg.Ports = *portsFlag
	}
	if *protocolFlag != "" {
		cfg.Common.Protocol = *protocolFlag
	}
	if *iconFlag != "" {
		cfg.Common.Icon = *iconFlag
	}
	if *ffmpegFlag != "" {
		cfg.FFmpegPath = *ffmpegFlag
	}
	if *metricsAddrFlag != "" {
		cfg.MetricsAddr = *metricsAddrFlag
	}
	if *codecFlag != "" {
		cfg.Common.Codec = *codecFlag
	}
	if *streamTypeFlag != "" {
		cfg.Common.StreamType = *streamTypeFlag
	}
	if *latencyFlag != "" {
		cfg.Common.Latency = *latencyFlag
	}
	if *driftFlag {
		cfg.Common.Drift = true
	}
	if *noFlushFlag {
		cfg.Common.Flush = false
	}
	if *maxVolFlag >= 0 {
		if *maxVolFlag > 100 {
			cfg.Common.MaxVolume = 100
		} else {
			cfg.Common.MaxVolume = *maxVolFlag
		}
	}
	if *maxPlayersFlag > 0 {
		cfg.MaxPlayers = *maxPlayersFlag
	}
	if *logFlag != "" {
		lvl := *logFlag
		if _, after, ok := strings.Cut(lvl, "="); ok {
			lvl = after
		}
		cfg.LogLevel = lvl
	}

	if *healthCheckFlag {
		return runHealthCheck(config.NormalizeMetricsAddr(cfg.MetricsAddr))
	}

	var logWriter io.Writer = os.Stderr
	if *logFileFlag != "" {
		f, openErr := os.OpenFile(*logFileFlag, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if openErr != nil {
			fmt.Fprintf(os.Stderr, "error opening log file %s: %v\n", *logFileFlag, openErr)
			return 1
		}
		defer f.Close()
		logWriter = f
	}

	levelVar := &slog.LevelVar{}
	levelVar.Set(parseLogLevel(cfg.LogLevel))
	logger := slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: levelVar}))

	logger.Info("Starting airsonos", "version", version)
	if !found {
		logger.Warn("no config file found, using defaults", "path", *cfgPathFlag)
	}

	if _, _, _, err := config.ParseLatency(cfg.Common.Latency); err != nil {
		logger.Error("invalid latency", "value", cfg.Common.Latency, "err", err)
		return 1
	}
	if _, _, err := config.ParsePortRange(cfg.Ports); err != nil {
		logger.Error("invalid ports", "value", cfg.Ports, "err", err)
		return 1
	}
	proto, err := config.NormalizeProtocol(cfg.Common.Protocol)
	if err != nil {
		logger.Error("invalid protocol", "value", cfg.Common.Protocol, "err", err)
		return 1
	}
	if proto == "" {
		proto = config.ProtocolAirPlay2
	}
	cfg.Common.Protocol = proto
	icon, err := config.NormalizeIcon(cfg.Common.Icon)
	if err != nil {
		logger.Error("invalid icon", "value", cfg.Common.Icon, "err", err)
		return 1
	}
	if icon == "" {
		icon = config.IconSpeaker
	}
	cfg.Common.Icon = icon
	cfg.MetricsAddr = config.NormalizeMetricsAddr(cfg.MetricsAddr)
	if cfg.MetricsAddr != "" {
		if _, _, err := net.SplitHostPort(cfg.MetricsAddr); err != nil {
			logger.Error("invalid metrics_addr", "value", cfg.MetricsAddr, "err", err)
			return 1
		}
	}

	if *discoverPath == "" {
		if cfg.UsesAirPlay2() {
			resolvedFFmpeg, err := ffmpeg.CheckBinary(cfg.FFmpegPath)
			if err != nil {
				logger.Error("ffmpeg check failed for AirPlay 2", "err", err)
				return 1
			}
			cfg.FFmpegPath = resolvedFFmpeg
			logger.Info("AirPlay protocol configured", "protocol", cfg.Common.Protocol, "ffmpeg", resolvedFFmpeg)
		} else {
			logger.Info("AirPlay protocol configured", "protocol", cfg.Common.Protocol)
		}
	}

	iface, bindIP, err := sonos.ResolveInterface(cfg.Binding)
	if err != nil {
		logger.Error("failed to resolve network interface", "binding", cfg.Binding, "err", err)
		return 1
	}
	logger.Info("Bound interface", "iface", iface.Name, "ip", bindIP.String())

	if *discoverPath != "" {
		return runDiscoveryOnly(cfg, bindIP, *discoverPath, *nameFmtFlag, logger)
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	var (
		mgrMu sync.Mutex
		mgr   *bridge.Manager
	)

	getMgr := func() *bridge.Manager {
		mgrMu.Lock()
		defer mgrMu.Unlock()
		return mgr
	}

	if !*nonInteractive {
		go runInteractiveConsole(sigCtx, stopSignals, getMgr, levelVar, *cfgPathFlag, logger)
	}

	var telemetrySrv *telemetry.Server
	if cfg.MetricsAddr != "" {
		telemetrySrv, err = telemetry.NewServer(telemetry.ServerConfig{
			Addr:    cfg.MetricsAddr,
			Version: version,
			Logger:  logger,
			HealthCheck: func() (bool, telemetry.PlayerStats) {
				m := getMgr()
				if m == nil {
					return false, telemetry.PlayerStats{}
				}
				st := m.Stats()
				return true, telemetry.PlayerStats{
					Coordinators: st.Coordinators,
					Slaves:       st.Slaves,
					Disabled:     st.Disabled,
					Streaming:    st.Streaming,
				}
			},
		})
		if err != nil {
			logger.Error("failed to start telemetry HTTP server", "addr", cfg.MetricsAddr, "err", err)
			return 1
		}
		logger.Info("Telemetry HTTP server started", "addr", telemetrySrv.Addr())
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = telemetrySrv.Close(shutdownCtx)
		}()
	}

	for {
		iface, bindIP, err = sonos.ResolveInterface(cfg.Binding)
		if err != nil {
			logger.Error("failed to resolve network interface", "binding", cfg.Binding, "err", err)
			return 1
		}

		restartCh := make(chan struct{}, 1)
		m, err := bridge.NewManager(bridge.Options{
			Config:     cfg,
			ConfigPath: *cfgPathFlag,
			AutoSave:   *autoSaveFlag,
			NameFormat: *nameFmtFlag,
			IfaceName:  iface.Name,
			HostIP:     bindIP,
			Logger:     logger,
			OnIPChange: func(newIP net.IP) {
				logger.Warn("Restarting stack due to host IP change", "newIP", newIP)
				select {
				case restartCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			logger.Error("failed to initialize bridge manager", "err", err)
			return 1
		}

		if err := m.Start(sigCtx); err != nil {
			logger.Error("failed to start bridge manager", "err", err)
			return 1
		}

		mgrMu.Lock()
		mgr = m
		mgrMu.Unlock()

		select {
		case <-sigCtx.Done():
			logger.Info("Shutting down airsonos...")
			mgrMu.Lock()
			mgr = nil
			mgrMu.Unlock()
			m.Stop()
			return 0
		case <-restartCh:
			mgrMu.Lock()
			mgr = nil
			mgrMu.Unlock()
			m.Stop()
			select {
			case <-sigCtx.Done():
				return 0
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

func runInteractiveConsole(ctx context.Context, shutdown context.CancelFunc, getMgr func() *bridge.Manager, levelVar *slog.LevelVar, defaultCfgPath string, logger *slog.Logger) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		fields := strings.Fields(strings.TrimSpace(scanner.Text()))
		if len(fields) == 0 {
			continue
		}
		cmd := strings.ToLower(fields[0])
		switch cmd {
		case "dump":
			if m := getMgr(); m != nil {
				fmt.Print(m.DumpDevices(false))
			}
		case "dumpall":
			if m := getMgr(); m != nil {
				fmt.Print(m.DumpDevices(true))
			}
		case "save":
			path := defaultCfgPath
			if len(fields) >= 2 {
				path = fields[1]
			}
			if m := getMgr(); m != nil {
				if err := m.SaveConfig(path); err != nil {
					logger.Error("save config failed", "path", path, "err", err)
				} else {
					logger.Info("Saved config", "path", path)
				}
			}
		case "loglevel", "maindbg", "raopdbg", "utildbg", "upnpdbg":
			if len(fields) >= 2 {
				levelVar.Set(parseLogLevel(fields[1]))
				logger.Info("Updated log level", "level", fields[1])
			}
		case "exit", "quit":
			shutdown()
			return
		default:
			fmt.Printf("commands: dump | dumpall | save [file] | loglevel <error|warn|info|debug> | exit\n")
		}
	}

	if ctx.Err() == nil {
		// Stdin closed (EOF) without -Z: keep running in headless mode until signal.
		logger.Info("stdin closed (EOF), switching to non-interactive mode")
	}
}

func runDiscoveryOnly(cfg *config.Config, bindIP net.IP, discoverPath, nameFmt string, logger *slog.Logger) int {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	events, err := sonos.DiscoverOnce(ctx, bindIP, 4*time.Second)
	if err != nil {
		logger.Error("SSDP discovery failed", "err", err)
		return 1
	}

	httpClient := &http.Client{Timeout: 3 * time.Second}
	soapClient := sonos.NewSOAPClient()
	var usedMACs [][6]byte

	for _, ev := range events {
		if ev.Type != sonos.SSDPDiscovery || ev.Location == "" {
			continue
		}
		info, err := sonos.FetchDescription(ctx, httpClient, ev.Location)
		if err != nil {
			logger.Debug("Skipping responder", "location", ev.Location, "reason", err)
			continue
		}

		eff, existing := cfg.EffectiveFor(info.UDN)
		var candidateMAC [6]byte
		if existing != nil && existing.MAC != "" {
			candidateMAC, _ = config.ParseMAC(existing.MAC)
		}
		mac := config.ResolveUniqueMAC(info.UDN, candidateMAC, usedMACs)
		usedMACs = append(usedMACs, mac)

		displayName := info.RoomName
		if displayName == "" {
			displayName = info.FriendlyName
		}
		name := config.FormatDeviceName(nameFmt, displayName)
		if existing != nil && existing.Name != "" {
			name = existing.Name
		}

		vol, _ := soapClient.GetVolume(ctx, info.RenderingCtrl)
		logger.Info("Discovered Sonos S2 speaker",
			"name", info.FriendlyName,
			"room", info.RoomName,
			"model", info.ModelName,
			"fw", info.DisplayVersion,
			"swGen", info.SwGen,
			"udn", info.UDN,
			"mac", config.FormatMAC(mac),
			"vol", strconv.Itoa(vol),
		)

		enabled := eff.Enabled
		cfg.UpsertDevice(config.DeviceConfig{
			UDN:     info.UDN,
			Name:    name,
			MAC:     config.FormatMAC(mac),
			Enabled: &enabled,
		})
	}

	if err := cfg.Save(discoverPath); err != nil {
		logger.Error("failed saving config", "path", discoverPath, "err", err)
		return 1
	}
	logger.Info("Saved Sonos S2 config", "path", discoverPath, "devices", len(cfg.Devices))
	return 0
}

func healthCheckURL(metricsAddr string) (string, error) {
	host, port, err := net.SplitHostPort(metricsAddr)
	if err != nil {
		return "", fmt.Errorf("invalid metrics_addr %q: %w", metricsAddr, err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

func runHealthCheck(metricsAddr string) int {
	if metricsAddr == "" {
		fmt.Fprintln(os.Stderr, "healthcheck failed: metrics_addr is disabled")
		return 1
	}
	url, err := healthCheckURL(metricsAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck failed: HTTP %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func parseLogLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "error":
		return slog.LevelError
	case "warn":
		return slog.LevelWarn
	case "debug", "sdebug":
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}
