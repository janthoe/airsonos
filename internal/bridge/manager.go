package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"airsonos/internal/codec"
	"airsonos/internal/codec/flac"
	"airsonos/internal/codec/wav"
	"airsonos/internal/config"
	"airsonos/internal/mdns"
	"airsonos/internal/raop"
	"airsonos/internal/sonos"
)

const (
	discoveryInterval  = 30 * time.Second
	topologyInterval   = 30 * time.Second
	ipCheckInterval    = 30 * time.Second
	pollInterval       = 500 * time.Millisecond
	playStartGrace     = 8 * time.Second
	genaSubTimeoutSec  = 120
	volumeEchoWindow   = 1000 * time.Millisecond
	defaultPresenceTTL = 120 * time.Second
)

// TransportClient abstracts Sonos UPnP SOAP calls for production and unit tests.
type TransportClient interface {
	SetAVTransportURI(ctx context.Context, svc sonos.ServiceInfo, uri, protocolInfo string, meta sonos.Metadata, streamType string) error
	Play(ctx context.Context, svc sonos.ServiceInfo) error
	Stop(ctx context.Context, svc sonos.ServiceInfo) error
	GetTransportInfo(ctx context.Context, svc sonos.ServiceInfo) (string, error)
	GetPositionInfo(ctx context.Context, svc sonos.ServiceInfo) (string, error)
	GetVolume(ctx context.Context, svc sonos.ServiceInfo) (int, error)
	SetVolume(ctx context.Context, svc sonos.ServiceInfo, volume int) error
	GetZoneGroupState(ctx context.Context, svc sonos.ServiceInfo) (string, error)
}

// SpeakerHandle abstracts an active AirPlay 1/2 RTSP server + mDNS advertisement.
type SpeakerHandle interface {
	Port() uint16
	NotifyPlay()
	NotifyPause()
	NotifyStop()
	NotifyVolume(norm float64)
	Close()
}

// SpeakerFactory creates virtual AirPlay speaker advertisements for coordinator devices.
type SpeakerFactory interface {
	StartSpeaker(hostIP net.IP, portBase, portRange uint16, devCfg config.CommonConfig, mac [6]byte, name, model string, onEvent func(raop.Event)) (SpeakerHandle, error)
}

// Options configures a Manager instance. All dependencies are optional and default to live implementations.
type Options struct {
	Config         *config.Config
	ConfigPath     string
	AutoSave       bool
	NameFormat     string
	IfaceName      string
	HostIP         net.IP
	Logger         *slog.Logger
	SOAP           TransportClient
	SpeakerFactory SpeakerFactory
	FetchDesc      func(ctx context.Context, descURL string) (*sonos.DeviceInfo, error)
	Now            func() time.Time
	OnIPChange     func(newIP net.IP)
	DisableNetwork bool
}

// Device represents one managed Sonos S2 player and its optional virtual AirPlay speaker.
type Device struct {
	mu sync.Mutex

	Info      sonos.DeviceInfo
	EffCfg    config.CommonConfig
	Name      string
	MAC       [6]byte
	Enabled   bool
	Running   bool
	Leaving   bool
	MasterUDN string
	IsSlave   bool

	State         string // STOPPED, PLAYING, PAUSED
	RaopState     raop.EventType
	ExpectStop    bool
	PlayEpoch     uint64
	PlayStartedAt time.Time

	Volume        float64
	VolumeStampRx time.Time
	VolumeStampTx time.Time

	LastSeen    time.Time
	ErrorCount  int
	StreamSeq   uint64
	Meta        sonos.Metadata
	GenASID     string
	GenATimeout int
	GenARenewAt time.Time

	Queue   *sonos.ActionQueue
	Speaker SpeakerHandle

	stopPoll context.CancelFunc
	pollDone chan struct{}
}

// Manager coordinates Sonos S2 discovery, grouping topology, GENA events, and AirPlay 1/2 servers.
type Manager struct {
	cfg        *config.Config
	cfgPath    string
	autoSave   bool
	nameFmt    string
	ifaceName  string
	pinnedIPv4 bool
	hostIP     net.IP
	logger     *slog.Logger

	soap           TransportClient
	httpClient     *http.Client
	fetchDesc      func(ctx context.Context, descURL string) (*sonos.DeviceInfo, error)
	speakerFactory SpeakerFactory
	mdnsPub        *mdns.Publisher
	gena           *sonos.GENAServer
	now            func() time.Time
	onIPChange     func(newIP net.IP)
	disableNet     bool

	portBase  uint16
	portRange uint16

	mu       sync.Mutex
	devices  map[string]*Device
	sidToUDN map[string]string
	usedMACs [][6]byte
	closed   bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewManager initializes a bridge Manager ready to Start().
func NewManager(opts Options) (*Manager, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("config is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SOAP == nil {
		opts.SOAP = sonos.NewSOAPClient()
	}
	httpClient := &http.Client{Timeout: 3 * time.Second}
	fetchDesc := opts.FetchDesc
	if fetchDesc == nil {
		fetchDesc = func(ctx context.Context, descURL string) (*sonos.DeviceInfo, error) {
			return sonos.FetchDescription(ctx, httpClient, descURL)
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nameFmt := opts.NameFormat
	if nameFmt == "" {
		nameFmt = "%s+"
	}

	portBase, portRange, err := config.ParsePortRange(opts.Config.Ports)
	if err != nil {
		return nil, err
	}

	pinnedIPv4 := net.ParseIP(strings.Split(opts.Config.Binding, ":")[0]).To4() != nil

	m := &Manager{
		cfg:        opts.Config,
		cfgPath:    opts.ConfigPath,
		autoSave:   opts.AutoSave,
		nameFmt:    nameFmt,
		ifaceName:  opts.IfaceName,
		pinnedIPv4: pinnedIPv4,
		hostIP:     opts.HostIP,
		logger:     opts.Logger,
		soap:       opts.SOAP,
		httpClient: httpClient,
		fetchDesc:  fetchDesc,
		now:        nowFn,
		onIPChange: opts.OnIPChange,
		disableNet: opts.DisableNetwork,
		portBase:   portBase,
		portRange:  portRange,
		devices:    make(map[string]*Device),
		sidToUDN:   make(map[string]string),
	}

	if opts.SpeakerFactory != nil {
		m.speakerFactory = opts.SpeakerFactory
	}

	return m, nil
}

// Start starts mDNS, GENA HTTP callbacks, SSDP discovery + passive multicast, and maintenance loops.
func (m *Manager) Start(parentCtx context.Context) error {
	m.ctx, m.cancel = context.WithCancel(parentCtx)

	if !m.disableNet {
		if m.hostIP == nil {
			iface, ip, err := sonos.ResolveInterface(m.cfg.Binding)
			if err != nil {
				m.cancel()
				return fmt.Errorf("resolve interface: %w", err)
			}
			m.hostIP = ip
			m.ifaceName = iface.Name
		}
		if m.speakerFactory == nil {
			pub, err := mdns.NewPublisher(m.ifaceName)
			if err != nil {
				m.cancel()
				return fmt.Errorf("start mDNS publisher: %w", err)
			}
			m.mdnsPub = pub
			m.speakerFactory = &liveSpeakerFactory{
				pub:        pub,
				ffmpegPath: m.cfg.FFmpegPath,
				logger:     m.logger,
			}
		}
		genaSrv, err := sonos.NewGENAServer(m.hostIP, func(sid string, vol int) {
			m.HandleGENANotify(sid, vol)
		})
		if err != nil {
			if m.mdnsPub != nil {
				m.mdnsPub.Close()
			}
			m.cancel()
			return fmt.Errorf("start GENA server: %w", err)
		}
		m.gena = genaSrv

		m.wg.Add(2)
		go m.discoveryLoop()
		go m.maintenanceLoop()
		m.startPassiveSSDP()
	}

	return nil
}

// Stop stops all AirPlay speakers, issues AVTransport Stop if playing, unsubscribes GENA, and waits cleanly.
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	devs := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devs = append(devs, d)
	}
	m.devices = make(map[string]*Device)
	m.sidToUDN = make(map[string]string)
	m.mu.Unlock()

	if m.cancel != nil {
		m.cancel()
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	for _, d := range devs {
		m.shutdownDevice(stopCtx, d)
	}

	if m.gena != nil {
		_ = m.gena.Close(stopCtx)
	}
	if m.mdnsPub != nil {
		m.mdnsPub.Close()
	}
	m.wg.Wait()
}

// AddOrUpdateDevice registers or refreshes a validated Sonos S2 device.
func (m *Manager) AddOrUpdateDevice(ctx context.Context, info *sonos.DeviceInfo) error {
	if info == nil || info.UDN == "" {
		return fmt.Errorf("invalid device info")
	}

	now := m.now()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	if existing, ok := m.devices[info.UDN]; ok {
		existing.mu.Lock()
		existing.LastSeen = now
		existing.Info = *info
		existing.mu.Unlock()
		m.mu.Unlock()
		return nil
	}

	eff, fileDev := m.cfg.EffectiveFor(info.UDN)
	var candidateMAC [6]byte
	if fileDev != nil && fileDev.MAC != "" {
		candidateMAC, _ = config.ParseMAC(fileDev.MAC)
	}
	mac := config.ResolveUniqueMAC(info.UDN, candidateMAC, m.usedMACs)
	m.usedMACs = append(m.usedMACs, mac)

	displayName := info.RoomName
	if displayName == "" {
		displayName = info.FriendlyName
	}
	name := config.FormatDeviceName(m.nameFmt, displayName)
	if fileDev != nil && fileDev.Name != "" {
		name = fileDev.Name
	}

	dev := &Device{
		Info:     *info,
		EffCfg:   eff,
		Name:     name,
		MAC:      mac,
		Enabled:  eff.Enabled,
		Running:  eff.Enabled,
		State:    "STOPPED",
		Volume:   -1,
		LastSeen: now,
	}
	qCtx := m.ctx
	if qCtx == nil {
		qCtx = context.Background()
	}
	dev.Queue = sonos.NewActionQueue(qCtx, func(err error) {
		m.logger.Warn("Sonos action error", "device", name, "err", err)
	})

	m.devices[info.UDN] = dev
	if m.autoSave && m.cfgPath != "" {
		enabled := eff.Enabled
		m.cfg.UpsertDevice(config.DeviceConfig{
			UDN:     info.UDN,
			Name:    name,
			MAC:     config.FormatMAC(mac),
			Enabled: &enabled,
		})
		_ = m.cfg.Save(m.cfgPath)
	}
	m.mu.Unlock()

	if !dev.Enabled {
		m.logger.Info("Sonos device disabled by config", "name", name, "udn", info.UDN)
		return nil
	}

	// Read initial volume and topology before starting AirPlay advertisement.
	if vol, err := m.soap.GetVolume(ctx, info.RenderingCtrl); err == nil {
		dev.mu.Lock()
		dev.Volume = float64(vol)
		dev.mu.Unlock()
	}

	// Check zone group coordinator status before advertising AirPlay.
	if err := m.SyncDeviceTopology(ctx, info.UDN); err != nil {
		m.logger.Debug("initial topology query failed, treating as standalone", "device", name, "err", err)
		dev.mu.Lock()
		isSlave := dev.IsSlave
		dev.mu.Unlock()
		if !isSlave {
			if startErr := m.ensureSpeakerLockedDevice(dev); startErr != nil {
				return startErr
			}
		}
	}

	if m.gena != nil && info.RenderingCtrl.EventURL != "" {
		sid, timeout, err := m.gena.Subscribe(ctx, info.RenderingCtrl.EventURL, genaSubTimeoutSec)
		if err != nil {
			m.logger.Warn("GENA subscribe failed", "device", name, "err", err)
		} else {
			dev.mu.Lock()
			dev.GenASID = sid
			dev.GenATimeout = timeout
			dev.GenARenewAt = m.now().Add(time.Duration(timeout/2) * time.Second)
			dev.mu.Unlock()

			m.mu.Lock()
			m.sidToUDN[sid] = info.UDN
			m.mu.Unlock()
		}
	}

	if !m.disableNet {
		m.startDevicePoller(dev)
	}

	m.logger.Info("Added Sonos S2 device", "name", name, "udn", info.UDN, "mac", config.FormatMAC(mac))
	return nil
}

// SyncDeviceTopology queries ZoneGroupTopology and promotes/demotes the device between coordinator and slave.
func (m *Manager) SyncDeviceTopology(ctx context.Context, udn string) error {
	dev := m.getDevice(udn)
	if dev == nil {
		return nil
	}

	dev.mu.Lock()
	if !dev.Running || dev.Leaving {
		dev.mu.Unlock()
		return nil
	}
	topoSvc := dev.Info.Topology
	dev.mu.Unlock()

	if topoSvc.ControlURL == "" {
		return m.ensureSpeakerLockedDevice(dev)
	}

	stateXML, err := m.soap.GetZoneGroupState(ctx, topoSvc)
	if err != nil {
		return err
	}

	known := m.knownDevicesSnapshot()
	masterUDN, zoneName, isSlave, err := sonos.ParseZoneGroupState(stateXML, udn, known)
	if err != nil {
		return err
	}

	dev.mu.Lock()
	if dev.Leaving || !dev.Running {
		dev.mu.Unlock()
		return nil
	}
	wasSlave := dev.IsSlave
	dev.IsSlave = isSlave
	dev.MasterUDN = masterUDN
	if zoneName != "" && dev.Info.RoomName == "" {
		dev.Info.RoomName = zoneName
	}
	spk := dev.Speaker
	if isSlave {
		dev.Speaker = nil
	}
	dev.mu.Unlock()

	if isSlave {
		if spk != nil {
			spk.Close()
		}
		if !wasSlave {
			m.logger.Info("Sonos device became group slave; AirPlay hidden", "device", dev.Name, "master", masterUDN)
		}
		return nil
	}

	return m.ensureSpeakerLockedDevice(dev)
}

func (m *Manager) ensureSpeakerLockedDevice(dev *Device) error {
	dev.mu.Lock()
	if !dev.Running || dev.Leaving || dev.IsSlave || dev.Speaker != nil {
		dev.mu.Unlock()
		return nil
	}
	eff := dev.EffCfg
	mac := dev.MAC
	name := dev.Name
	model := dev.Info.ModelName
	udn := dev.Info.UDN
	factory := m.speakerFactory
	dev.mu.Unlock()

	if factory == nil {
		return nil
	}

	spk, err := factory.StartSpeaker(m.hostIP, m.portBase, m.portRange, eff, mac, name, model, func(ev raop.Event) {
		m.HandleRAOPEvent(udn, ev)
	})
	if err != nil {
		return err
	}

	dev.mu.Lock()
	if dev.Leaving || !dev.Running || dev.IsSlave || dev.Speaker != nil {
		dev.mu.Unlock()
		spk.Close()
		return nil
	}
	dev.Speaker = spk
	dev.mu.Unlock()
	m.logger.Info("Started AirPlay advertisement", "device", name, "protocol", eff.Protocol, "rtspPort", spk.Port())
	return nil
}

// HandleSSDPByeBye handles an SSDP ssdp:byebye event idempotently even if called repeatedly while leaving.
func (m *Manager) HandleSSDPByeBye(udnOrUSN string) {
	targetUUID := sonos.StripUUIDPrefix(strings.Split(udnOrUSN, "::")[0])
	if targetUUID == "" {
		return
	}

	m.mu.Lock()
	var matchedUDN string
	for udn := range m.devices {
		if strings.EqualFold(sonos.StripUUIDPrefix(udn), targetUUID) {
			matchedUDN = udn
			break
		}
	}
	matched, ok := m.detachDeviceLocked(matchedUDN)
	m.mu.Unlock()
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m.shutdownDevice(ctx, matched)
	m.logger.Info("Removed Sonos device (byebye)", "device", matched.Name, "udn", matchedUDN)
}

// CheckPresence checks devices whose LastSeen age exceeds ttl.
// If FetchDescription still succeeds, LastSeen is refreshed and the device stays alive.
// If unreachable, the device is evicted cleanly.
func (m *Manager) CheckPresence(ctx context.Context, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	now := m.now()

	m.mu.Lock()
	var expired []*Device
	for _, d := range m.devices {
		d.mu.Lock()
		stale := !d.Leaving && now.Sub(d.LastSeen) > ttl
		d.mu.Unlock()
		if stale {
			expired = append(expired, d)
		}
	}
	m.mu.Unlock()

	for _, d := range expired {
		d.mu.Lock()
		descURL := d.Info.DescURL
		udn := d.Info.UDN
		d.mu.Unlock()

		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := m.fetchDesc(probeCtx, descURL)
		cancel()

		if err == nil {
			d.mu.Lock()
			d.LastSeen = m.now()
			d.mu.Unlock()
			m.logger.Debug("Presence probe succeeded", "device", d.Name, "udn", udn)
			continue
		}

		m.logger.Info("Presence timeout, removing unreachable device", "device", d.Name, "udn", udn, "err", err)
		m.removeDevice(udn)
	}
}

// detachDeviceLocked marks udn as leaving, stops it, and removes it from m.devices
// and m.sidToUDN. Caller must hold m.mu.
func (m *Manager) detachDeviceLocked(udn string) (*Device, bool) {
	d, ok := m.devices[udn]
	if !ok {
		return nil, false
	}
	d.mu.Lock()
	if d.Leaving {
		d.mu.Unlock()
		return nil, false
	}
	d.Leaving = true
	d.Running = false
	sid := d.GenASID
	d.mu.Unlock()

	delete(m.devices, udn)
	if sid != "" {
		delete(m.sidToUDN, sid)
	}
	return d, true
}

func (m *Manager) removeDevice(udn string) {
	m.mu.Lock()
	d, ok := m.detachDeviceLocked(udn)
	m.mu.Unlock()
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m.shutdownDevice(ctx, d)
}

func (m *Manager) shutdownDevice(ctx context.Context, d *Device) {
	d.mu.Lock()
	d.Leaving = true
	d.Running = false
	spk := d.Speaker
	d.Speaker = nil
	stopPoll := d.stopPoll
	pollDone := d.pollDone
	wasPlaying := d.State == "PLAYING" || d.RaopState == raop.EventPlay
	avtSvc := d.Info.AVTransport
	rendSvc := d.Info.RenderingCtrl
	sid := d.GenASID
	queue := d.Queue
	d.mu.Unlock()

	if stopPoll != nil {
		stopPoll()
	}
	if pollDone != nil {
		<-pollDone
	}
	if spk != nil {
		spk.Close()
	}
	if wasPlaying && avtSvc.ControlURL != "" {
		_ = m.soap.Stop(ctx, avtSvc)
	}
	if sid != "" && m.gena != nil && rendSvc.EventURL != "" {
		_ = m.gena.Unsubscribe(ctx, rendSvc.EventURL, sid)
	}
	if queue != nil {
		queue.Close()
	}
}

// HandleRAOPEvent handles events emitted by an AirPlay RTSP server.
func (m *Manager) HandleRAOPEvent(udn string, ev raop.Event) {
	dev := m.getDevice(udn)
	if dev == nil {
		return
	}

	switch ev.Type {
	case raop.EventStream:
		dev.mu.Lock()
		if dev.Running && !dev.Leaving {
			dev.ExpectStop = false
		}
		dev.mu.Unlock()

	case raop.EventPlay:
		dev.mu.Lock()
		if !dev.Running || dev.Leaving || dev.IsSlave {
			dev.mu.Unlock()
			return
		}
		dev.StreamSeq++
		seq := dev.StreamSeq
		avtSvc := dev.Info.AVTransport
		meta := sonos.Metadata{
			Title:      dev.Meta.Title,
			Artist:     dev.Meta.Artist,
			Album:      dev.Meta.Album,
			Artwork:    dev.Meta.Artwork,
			Track:      dev.Meta.Track,
			DurationMs: dev.Meta.DurationMs,
		}
		if meta.Artwork == "" && dev.EffCfg.ArtWork != "" {
			meta.Artwork = dev.EffCfg.ArtWork
		}
		streamType := dev.EffCfg.StreamType
		codecSpec := dev.EffCfg.Codec
		queue := dev.Queue
		dev.State = "PLAYING"
		dev.RaopState = raop.EventPlay
		dev.ExpectStop = false
		dev.PlayEpoch++
		dev.PlayStartedAt = m.now()
		dev.mu.Unlock()

		ext, proto := codecStreamAttrs(codecSpec)
		ipStr := "127.0.0.1"
		if m.hostIP != nil {
			ipStr = m.hostIP.String()
		}
		streamURI := fmt.Sprintf("http://%s:%d/stream-%d.%s", ipStr, ev.HTTPPort, seq, ext)
		queue.Enqueue(func(ctx context.Context) error {
			if err := m.soap.SetAVTransportURI(ctx, avtSvc, streamURI, proto, meta, streamType); err != nil {
				return err
			}
			return m.soap.Play(ctx, avtSvc)
		})

	case raop.EventFlush, raop.EventStop:
		dev.mu.Lock()
		if !dev.Running || dev.Leaving {
			dev.mu.Unlock()
			return
		}
		shouldStop := dev.State != "STOPPED" || dev.RaopState == raop.EventPlay
		dev.RaopState = ev.Type
		dev.State = "STOPPED"
		if shouldStop {
			dev.ExpectStop = true
		}
		dev.PlayEpoch++
		dev.PlayStartedAt = time.Time{}
		avtSvc := dev.Info.AVTransport
		queue := dev.Queue
		dev.mu.Unlock()

		if shouldStop && queue != nil {
			queue.FlushAndEnqueue(func(ctx context.Context) error {
				return m.soap.Stop(ctx, avtSvc)
			})
		}

	case raop.EventPause:
		dev.mu.Lock()
		if dev.Running && !dev.Leaving && dev.State == "PLAYING" {
			dev.RaopState = raop.EventPause
		}
		dev.mu.Unlock()

	case raop.EventMetadata:
		dev.mu.Lock()
		if dev.Running && !dev.Leaving {
			dev.Meta = sonos.Metadata{
				Title:  ev.Metadata.Title,
				Artist: ev.Metadata.Artist,
				Album:  ev.Metadata.Album,
			}
		}
		dev.mu.Unlock()

	case raop.EventVolume:
		m.HandleRAOPVolume(udn, ev.Volume)
	}
}

// HandleRAOPVolume applies an AirPlay volume [0..1] across a coordinator and its slaves,
// suppressing echoes within 1000 ms of the last incoming Sonos GENA volume update.
func (m *Manager) HandleRAOPVolume(udn string, norm float64) bool {
	dev := m.getDevice(udn)
	if dev == nil {
		return false
	}

	now := m.now()
	dev.mu.Lock()
	if !dev.Running || dev.Leaving || dev.IsSlave {
		dev.mu.Unlock()
		return false
	}
	if !dev.VolumeStampRx.IsZero() && now.Sub(dev.VolumeStampRx) < volumeEchoWindow {
		dev.mu.Unlock()
		return false
	}
	dev.VolumeStampTx = now
	maxVol := dev.EffCfg.MaxVolume
	if maxVol < 0 {
		maxVol = 100
	}
	dev.mu.Unlock()

	members := m.groupMembers(udn)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	vols := make([]float64, len(members))
	for i, member := range members {
		member.mu.Lock()
		rendSvc := member.Info.RenderingCtrl
		cached := member.Volume
		member.mu.Unlock()

		if cached < 0 {
			if v, err := m.soap.GetVolume(ctx, rendSvc); err == nil {
				cached = float64(v)
			} else {
				cached = 0
			}
		}
		vols[i] = cached
	}

	scaled := sonos.ScaleGroupVolumes(vols, norm, maxVol)
	for i, member := range members {
		member.mu.Lock()
		member.Volume = scaled[i]
		member.VolumeStampTx = now
		rendSvc := member.Info.RenderingCtrl
		member.mu.Unlock()
		_ = m.soap.SetVolume(ctx, rendSvc, int(math.Round(scaled[i])))
	}
	return true
}

// HandleGENANotify processes an incoming Sonos RenderingControl Master volume event,
// suppressing echoes within 1000 ms of the last outgoing AirPlay volume change.
func (m *Manager) HandleGENANotify(sid string, vol int) bool {
	m.mu.Lock()
	udn := m.sidToUDN[sid]
	m.mu.Unlock()
	if udn == "" {
		return false
	}
	dev := m.getDevice(udn)
	if dev == nil {
		return false
	}

	now := m.now()
	dev.mu.Lock()
	if !dev.Running || dev.Leaving {
		dev.mu.Unlock()
		return false
	}
	dev.Volume = float64(vol)
	coordUDN := udn
	if dev.IsSlave && dev.MasterUDN != "" {
		coordUDN = dev.MasterUDN
	}
	dev.mu.Unlock()

	coord := m.getDevice(coordUDN)
	if coord == nil {
		return false
	}

	coord.mu.Lock()
	if !coord.VolumeStampTx.IsZero() && now.Sub(coord.VolumeStampTx) < volumeEchoWindow {
		coord.mu.Unlock()
		return false
	}
	coord.VolumeStampRx = now
	spk := coord.Speaker
	coord.mu.Unlock()

	members := m.groupMembers(coordUDN)
	vols := make([]float64, 0, len(members))
	for _, mem := range members {
		mem.mu.Lock()
		v := mem.Volume
		mem.mu.Unlock()
		if v >= 0 {
			vols = append(vols, v)
		}
	}
	avg := sonos.CalcGroupVolume(vols)
	if avg < 0 {
		avg = float64(vol)
	}

	if spk != nil {
		spk.NotifyVolume(avg / 100.0)
	}
	return true
}

// HandleTransportState processes a Sonos AVTransport state string (PLAYING, STOPPED, NO_MEDIA_PRESENT, PAUSED_PLAYBACK)
// matching airsonos.c MRThread / ActionHandler semantics.
func (m *Manager) HandleTransportState(udn, transportState string) (raopStopped bool) {
	dev := m.getDevice(udn)
	if dev == nil {
		return false
	}

	var notifyAction string
	now := m.now()
	dev.mu.Lock()
	if !dev.Running || dev.Leaving {
		dev.mu.Unlock()
		return false
	}
	devName := dev.Name

	switch transportState {
	case "STOPPED", "NO_MEDIA_PRESENT":
		if !dev.PlayStartedAt.IsZero() {
			elapsed := now.Sub(dev.PlayStartedAt)
			if elapsed >= 0 && elapsed < playStartGrace {
				dev.mu.Unlock()
				m.logger.Debug("Ignoring transient Sonos stop during startup grace window",
					"device", devName, "state", transportState, "elapsed", elapsed)
				return false
			}
		}
		dev.PlayStartedAt = time.Time{}
		if dev.State != "STOPPED" {
			if dev.RaopState == raop.EventPlay && !dev.ExpectStop {
				notifyAction = "stop"
				raopStopped = true
			}
			dev.State = "STOPPED"
			dev.RaopState = raop.EventStop
			dev.ExpectStop = false
		}
	case "PLAYING":
		dev.PlayStartedAt = time.Time{}
		if dev.State != "PLAYING" {
			dev.State = "PLAYING"
			if dev.RaopState != raop.EventPlay {
				notifyAction = "play"
				dev.RaopState = raop.EventPlay
			}
		}
	case "PAUSED_PLAYBACK":
		dev.PlayStartedAt = time.Time{}
		if dev.State != "PAUSED" {
			dev.State = "PAUSED"
			if dev.RaopState == raop.EventPlay {
				notifyAction = "pause"
				dev.RaopState = raop.EventPause
			}
		}
	}
	spk := dev.Speaker
	dev.mu.Unlock()

	if notifyAction != "" {
		m.logger.Info("Sonos transport state changed; notifying AirPlay",
			"device", devName, "state", transportState, "action", notifyAction)
	}
	if spk != nil {
		switch notifyAction {
		case "stop":
			spk.NotifyStop()
		case "play":
			spk.NotifyPlay()
		case "pause":
			spk.NotifyPause()
		}
	}
	return raopStopped
}

// RegisterGENASIDForTest binds a GENA SID to a device UDN for deterministic unit tests.
func (m *Manager) RegisterGENASIDForTest(sid, udn string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sidToUDN[sid] = udn
}

// HasDevice reports whether udn is currently tracked in the active device table.
func (m *Manager) HasDevice(udn string) bool {
	return m.getDevice(udn) != nil
}

// Stats holds a point-in-time snapshot of managed Sonos S2 player counts.
type Stats struct {
	Coordinators int
	Slaves       int
	Disabled     int
	Streaming    int
}

// Stats returns a snapshot of player counts grouped by role and playback state.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	devs := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devs = append(devs, d)
	}
	m.mu.Unlock()

	var st Stats
	for _, d := range devs {
		d.mu.Lock()
		switch {
		case !d.Enabled:
			st.Disabled++
		case d.IsSlave:
			st.Slaves++
		default:
			st.Coordinators++
		}
		if d.State == "PLAYING" {
			st.Streaming++
		}
		d.mu.Unlock()
	}
	return st
}

// DumpDevices formats active (or all including disabled) devices for interactive console inspection.
func (m *Manager) DumpDevices(all bool) string {
	m.mu.Lock()
	devs := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devs = append(devs, d)
	}
	m.mu.Unlock()

	sort.Slice(devs, func(i, j int) bool {
		return devs[i].Name < devs[j].Name
	})

	var b strings.Builder
	for _, d := range devs {
		d.mu.Lock()
		if !all && !d.Running {
			d.mu.Unlock()
			continue
		}
		var spkPort uint16
		if d.Speaker != nil {
			spkPort = d.Speaker.Port()
		}
		fmt.Fprintf(&b, "%-24s mac=%s udn=%s state=%s slave=%v master=%s rtspPort=%d vol=%.1f err=%d\n",
			d.Name, config.FormatMAC(d.MAC), d.Info.UDN, d.State, d.IsSlave, d.MasterUDN, spkPort, d.Volume, d.ErrorCount)
		d.mu.Unlock()
	}
	if b.Len() == 0 {
		return "(no active devices)\n"
	}
	return b.String()
}

// SaveConfig writes the current config + discovered devices YAML to path.
func (m *Manager) SaveConfig(path string) error {
	m.mu.Lock()
	for _, d := range m.devices {
		d.mu.Lock()
		enabled := d.Enabled
		m.cfg.UpsertDevice(config.DeviceConfig{
			UDN:     d.Info.UDN,
			Name:    d.Name,
			MAC:     config.FormatMAC(d.MAC),
			Enabled: &enabled,
		})
		d.mu.Unlock()
	}
	m.mu.Unlock()
	return m.cfg.Save(path)
}

func (m *Manager) startDevicePoller(dev *Device) {
	pCtx, cancel := context.WithCancel(m.ctx)
	done := make(chan struct{})
	dev.mu.Lock()
	dev.stopPoll = cancel
	dev.pollDone = done
	dev.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(done)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()

		ticks := 0
		for {
			select {
			case <-pCtx.Done():
				return
			case <-ticker.C:
			}

			dev.mu.Lock()
			active := dev.Running && !dev.Leaving && !dev.IsSlave
			inFlight := dev.Queue != nil && dev.Queue.InFlight()
			idle := dev.State == "STOPPED" && dev.RaopState != raop.EventPlay
			epoch := dev.PlayEpoch
			avtSvc := dev.Info.AVTransport
			udn := dev.Info.UDN
			dev.mu.Unlock()

			if !active || inFlight || idle {
				continue
			}

			callCtx, callCancel := context.WithTimeout(pCtx, 2*time.Second)
			trState, err := m.soap.GetTransportInfo(callCtx, avtSvc)
			callCancel()
			if err != nil {
				dev.mu.Lock()
				dev.ErrorCount++
				dev.mu.Unlock()
				continue
			}
			dev.mu.Lock()
			dev.ErrorCount = 0
			stale := dev.PlayEpoch != epoch || (dev.Queue != nil && dev.Queue.InFlight())
			dev.mu.Unlock()
			if stale {
				continue
			}
			m.HandleTransportState(udn, trState)

			ticks++
			if ticks%2 == 0 {
				posCtx, posCancel := context.WithTimeout(pCtx, 2*time.Second)
				_, _ = m.soap.GetPositionInfo(posCtx, avtSvc)
				posCancel()
			}
		}
	}()
}

func (m *Manager) discoveryLoop() {
	defer m.wg.Done()
	m.runDiscoveryScan()

	ticker := time.NewTicker(discoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.runDiscoveryScan()
		}
	}
}

func (m *Manager) runDiscoveryScan() {
	discCtx, discCancel := context.WithTimeout(m.ctx, 4*time.Second)
	events, err := sonos.DiscoverOnce(discCtx, m.hostIP, 3*time.Second)
	discCancel()
	if err != nil {
		m.logger.Debug("SSDP search error", "err", err)
		return
	}
	for _, ev := range events {
		switch ev.Type {
		case sonos.SSDPDiscovery:
			if ev.Location == "" {
				continue
			}
			devCtx, devCancel := context.WithTimeout(m.ctx, 5*time.Second)
			info, err := m.fetchDesc(devCtx, ev.Location)
			if err == nil {
				_ = m.AddOrUpdateDevice(devCtx, info)
			}
			devCancel()
		case sonos.SSDPByeBye:
			m.HandleSSDPByeBye(ev.USN)
		}
	}

	presCtx, presCancel := context.WithTimeout(m.ctx, 5*time.Second)
	m.CheckPresence(presCtx, defaultPresenceTTL)
	presCancel()
}

func (m *Manager) maintenanceLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(topologyInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.refreshTopologyAndGENA()
			m.checkHostIPChange()
		}
	}
}

func (m *Manager) refreshTopologyAndGENA() {
	known := m.knownDevicesSnapshot()
	now := m.now()

	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	for _, k := range known {
		if !k.Running {
			continue
		}
		_ = m.SyncDeviceTopology(ctx, k.UDN)

		d := m.getDevice(k.UDN)
		if d == nil {
			continue
		}
		d.mu.Lock()
		sid := d.GenASID
		renewAt := d.GenARenewAt
		eventURL := d.Info.RenderingCtrl.EventURL
		timeout := d.GenATimeout
		d.mu.Unlock()

		if m.gena != nil && eventURL != "" && (sid == "" || now.After(renewAt)) {
			if sid != "" {
				if actual, err := m.gena.Renew(ctx, eventURL, sid, timeout); err == nil {
					d.mu.Lock()
					d.GenATimeout = actual
					d.GenARenewAt = m.now().Add(time.Duration(actual/2) * time.Second)
					d.mu.Unlock()
					continue
				}
			}
			if newSID, actual, err := m.gena.Subscribe(ctx, eventURL, genaSubTimeoutSec); err == nil {
				d.mu.Lock()
				oldSID := d.GenASID
				d.GenASID = newSID
				d.GenATimeout = actual
				d.GenARenewAt = m.now().Add(time.Duration(actual/2) * time.Second)
				d.mu.Unlock()

				m.mu.Lock()
				if oldSID != "" {
					delete(m.sidToUDN, oldSID)
				}
				m.sidToUDN[newSID] = k.UDN
				m.mu.Unlock()
			}
		}
	}
}

func (m *Manager) checkHostIPChange() {
	if m.pinnedIPv4 {
		return
	}
	_, ip, err := sonos.ResolveInterface(m.cfg.Binding)
	if err != nil || ip == nil {
		return
	}
	if !ip.Equal(m.hostIP) {
		m.logger.Warn("Host IPv4 changed", "old", m.hostIP, "new", ip)
		if m.onIPChange != nil {
			m.onIPChange(ip)
		}
	}
}

func (m *Manager) startPassiveSSDP() {
	mcastAddr, err := net.ResolveUDPAddr("udp4", sonos.SSDPAddr)
	if err != nil {
		return
	}
	var iface *net.Interface
	if m.ifaceName != "" {
		iface, _ = net.InterfaceByName(m.ifaceName)
	}
	conn, err := net.ListenMulticastUDP("udp4", iface, mcastAddr)
	if err != nil {
		m.logger.Debug("passive SSDP multicast unavailable", "err", err)
		return
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer conn.Close()

		go func() {
			<-m.ctx.Done()
			_ = conn.Close()
		}()

		buf := make([]byte, 8192)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				if m.ctx.Err() != nil {
					return
				}
				continue
			}
			ev, ok := sonos.ParseSSDPMessage(buf[:n])
			if !ok {
				continue
			}
			switch ev.Type {
			case sonos.SSDPByeBye:
				m.HandleSSDPByeBye(ev.USN)
			case sonos.SSDPDiscovery:
				if ev.Location != "" {
					ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
					if info, err := m.fetchDesc(ctx, ev.Location); err == nil {
						_ = m.AddOrUpdateDevice(ctx, info)
					}
					cancel()
				}
			case sonos.SSDPGroupUpdate:
				ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
				for _, k := range m.knownDevicesSnapshot() {
					if k.Running {
						_ = m.SyncDeviceTopology(ctx, k.UDN)
					}
				}
				cancel()
			}
		}
	}()
}

func (m *Manager) getDevice(udn string) *Device {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.devices[udn]
}

func (m *Manager) knownDevicesSnapshot() []sonos.KnownDevice {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]sonos.KnownDevice, 0, len(m.devices))
	for udn, d := range m.devices {
		d.mu.Lock()
		out = append(out, sonos.KnownDevice{
			UDN:     udn,
			Running: d.Running && !d.Leaving,
		})
		d.mu.Unlock()
	}
	return out
}

func (m *Manager) groupMembers(coordUDN string) []*Device {
	m.mu.Lock()
	defer m.mu.Unlock()
	var members []*Device
	if coord, ok := m.devices[coordUDN]; ok {
		members = append(members, coord)
	}
	for udn, d := range m.devices {
		if udn == coordUDN {
			continue
		}
		d.mu.Lock()
		isChild := d.IsSlave && d.MasterUDN == coordUDN
		d.mu.Unlock()
		if isChild {
			members = append(members, d)
		}
	}
	return members
}

func codecStreamAttrs(spec string) (ext, protocolInfo string) {
	name, _, err := codec.ParseSpec(spec)
	if err == nil && name == "wav" {
		w := wav.New()
		return w.Ext(), w.ProtocolInfo()
	}
	f, _ := flac.New(4096)
	return f.Ext(), f.ProtocolInfo()
}
