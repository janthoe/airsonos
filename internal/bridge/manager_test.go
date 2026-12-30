package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"airsonos/internal/airplay2"
	"airsonos/internal/config"
	"airsonos/internal/dmap"
	"airsonos/internal/raop"
	"airsonos/internal/sonos"
)

type mockSOAP struct {
	mu          sync.Mutex
	volumes     map[string]int
	setVolCalls []struct {
		url string
		vol int
	}
	zoneXML            string
	zoneErr            error
	playCount          int
	stopCount          int
	onGetTransportInfo func(ctx context.Context) (string, error)
}

func newMockSOAP() *mockSOAP {
	return &mockSOAP{volumes: make(map[string]int)}
}

func (s *mockSOAP) SetAVTransportURI(context.Context, sonos.ServiceInfo, string, string, sonos.Metadata, string) error {
	return nil
}

func (s *mockSOAP) Play(context.Context, sonos.ServiceInfo) error {
	s.mu.Lock()
	s.playCount++
	s.mu.Unlock()
	return nil
}

func (s *mockSOAP) Stop(context.Context, sonos.ServiceInfo) error {
	s.mu.Lock()
	s.stopCount++
	s.mu.Unlock()
	return nil
}

func (s *mockSOAP) GetTransportInfo(ctx context.Context, _ sonos.ServiceInfo) (string, error) {
	s.mu.Lock()
	fn := s.onGetTransportInfo
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return "STOPPED", nil
}

func (s *mockSOAP) GetPositionInfo(context.Context, sonos.ServiceInfo) (string, error) {
	return "", nil
}

func (s *mockSOAP) GetVolume(_ context.Context, svc sonos.ServiceInfo) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.volumes[svc.ControlURL]; ok {
		return v, nil
	}
	return 25, nil
}

func (s *mockSOAP) SetVolume(_ context.Context, svc sonos.ServiceInfo, volume int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes[svc.ControlURL] = volume
	s.setVolCalls = append(s.setVolCalls, struct {
		url string
		vol int
	}{url: svc.ControlURL, vol: volume})
	return nil
}

func (s *mockSOAP) GetZoneGroupState(context.Context, sonos.ServiceInfo) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.zoneXML, s.zoneErr
}

type mockSpeaker struct {
	port      uint16
	plays     atomic.Int32
	pauses    atomic.Int32
	stops     atomic.Int32
	closed    atomic.Int32
	mu        sync.Mutex
	volNotifs []float64
}

func (s *mockSpeaker) Port() uint16 { return s.port }
func (s *mockSpeaker) NotifyPlay()  { s.plays.Add(1) }
func (s *mockSpeaker) NotifyPause() { s.pauses.Add(1) }
func (s *mockSpeaker) NotifyStop()  { s.stops.Add(1) }
func (s *mockSpeaker) Close()       { s.closed.Add(1) }
func (s *mockSpeaker) NotifyVolume(v float64) {
	s.mu.Lock()
	s.volNotifs = append(s.volNotifs, v)
	s.mu.Unlock()
}

type mockSpeakerFactory struct {
	mu          sync.Mutex
	nextPort    uint16
	created     []*mockSpeaker
	byName      map[string]*mockSpeaker
	protoByName map[string]string
}

func newMockSpeakerFactory() *mockSpeakerFactory {
	return &mockSpeakerFactory{
		nextPort:    7000,
		byName:      make(map[string]*mockSpeaker),
		protoByName: make(map[string]string),
	}
}

func (f *mockSpeakerFactory) StartSpeaker(_ net.IP, _, _ uint16, devCfg config.CommonConfig, _ [6]byte, name, _ string, _ func(raop.Event)) (SpeakerHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPort++
	sp := &mockSpeaker{port: f.nextPort}
	f.created = append(f.created, sp)
	f.byName[name] = sp
	f.protoByName[name] = devCfg.Protocol
	return sp, nil
}

func makeSonosInfo(uuid, room, ip string) *sonos.DeviceInfo {
	base := "http://" + ip + ":1400"
	return &sonos.DeviceInfo{
		UDN:          "uuid:" + uuid,
		DescURL:      base + "/xml/device_description.xml",
		RoomName:     room,
		FriendlyName: room,
		ModelName:    "Sonos One SL",
		SwGen:        2,
		AVTransport: sonos.ServiceInfo{
			Type:       sonos.AVTransportPrefix + ":1",
			ControlURL: base + "/MediaRenderer/AVTransport/Control",
			EventURL:   base + "/MediaRenderer/AVTransport/Event",
		},
		RenderingCtrl: sonos.ServiceInfo{
			Type:       sonos.RenderingControlPrefix + ":1",
			ControlURL: base + "/MediaRenderer/RenderingControl/Control",
			EventURL:   base + "/MediaRenderer/RenderingControl/Event",
		},
		Topology: sonos.ServiceInfo{
			Type:       sonos.ZoneGroupTopologyPrefix + ":1",
			ControlURL: base + "/ZoneGroupTopology/Control",
			EventURL:   base + "/ZoneGroupTopology/Event",
		},
	}
}

func TestManager_VolumeEchoSuppressionBoundaries(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	soap := newMockSOAP()
	factory := newMockSpeakerFactory()
	cfg := config.Default()

	m, err := NewManager(Options{
		Config:         cfg,
		HostIP:         net.ParseIP("127.0.0.1"),
		SOAP:           soap,
		SpeakerFactory: factory,
		Now:            clock,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
	soap.volumes[office.RenderingCtrl.ControlURL] = 30
	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("AddOrUpdateDevice: %v", err)
	}
	m.RegisterGENASIDForTest("uuid:sub-office", office.UDN)

	// 1. Outgoing RAOP volume at t=0 sets VolumeStampTx=t0 -> SetVolume called.
	if !m.HandleRAOPVolume(office.UDN, 0.50) {
		t.Fatal("initial HandleRAOPVolume must be accepted")
	}

	// Echoed GENA notify at 0 ms and 999 ms must be suppressed.
	if m.HandleGENANotify("uuid:sub-office", 50) {
		t.Fatal("GENA notify at 0ms must be suppressed")
	}
	advance(999 * time.Millisecond)
	if m.HandleGENANotify("uuid:sub-office", 50) {
		t.Fatal("GENA notify at 999ms must be suppressed")
	}

	// At exact 1000 ms boundary -> accepted.
	advance(1 * time.Millisecond)
	if !m.HandleGENANotify("uuid:sub-office", 42) {
		t.Fatal("GENA notify at 1000ms must be accepted")
	}
	sp := factory.byName["Office+"]
	sp.mu.Lock()
	if len(sp.volNotifs) != 1 || sp.volNotifs[0] != 0.42 {
		sp.mu.Unlock()
		t.Fatalf("volNotifs=%v, want [0.42]", sp.volNotifs)
	}
	sp.mu.Unlock()

	// 2. Incoming GENA set VolumeStampRx=1000ms. RAOP echo at 0ms and 999ms suppressed, 1001ms accepted.
	if m.HandleRAOPVolume(office.UDN, 0.60) {
		t.Fatal("RAOP volume at 0ms after GENA must be suppressed")
	}
	advance(999 * time.Millisecond)
	if m.HandleRAOPVolume(office.UDN, 0.60) {
		t.Fatal("RAOP volume at 999ms after GENA must be suppressed")
	}
	advance(2 * time.Millisecond) // 1001ms
	if !m.HandleRAOPVolume(office.UDN, 0.60) {
		t.Fatal("RAOP volume at 1001ms after GENA must be accepted")
	}
}

func TestManager_MasterSlaveTransitions_ByeBye_Presence_NoMedia(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	soap := newMockSOAP()
	factory := newMockSpeakerFactory()
	probeReachable := map[string]bool{}
	var probeMu sync.Mutex

	cfg := config.Default()
	m, err := NewManager(Options{
		Config:         cfg,
		HostIP:         net.ParseIP("127.0.0.1"),
		SOAP:           soap,
		SpeakerFactory: factory,
		Now:            clock,
		DisableNetwork: true,
		FetchDesc: func(_ context.Context, descURL string) (*sonos.DeviceInfo, error) {
			probeMu.Lock()
			ok := probeReachable[descURL]
			probeMu.Unlock()
			if !ok {
				return nil, errors.New("connection refused")
			}
			return makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250"), nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
	dining := makeSonosInfo("RINCON_DINING", "Dining Room", "192.168.86.64")

	// Standalone topology initially.
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
		<ZoneGroup Coordinator="RINCON_DINING"><ZoneGroupMember UUID="RINCON_DINING" ZoneName="Dining Room"/></ZoneGroup>
	</ZoneGroups>`

	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("Add Office: %v", err)
	}
	if err := m.AddOrUpdateDevice(context.Background(), dining); err != nil {
		t.Fatalf("Add Dining: %v", err)
	}
	diningSpk := factory.byName["Dining Room+"]
	if diningSpk == nil || diningSpk.closed.Load() != 0 {
		t.Fatal("expected Dining Room standalone AirPlay speaker running")
	}

	// 1. Group Dining Room as slave of Office -> Dining Room AirPlay must be torn down.
	soap.mu.Lock()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE">
			<ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/>
			<ZoneGroupMember UUID="RINCON_DINING" ZoneName="Dining Room"/>
		</ZoneGroup>
	</ZoneGroups>`
	soap.mu.Unlock()
	if err := m.SyncDeviceTopology(context.Background(), dining.UDN); err != nil {
		t.Fatalf("SyncDeviceTopology slave: %v", err)
	}
	if diningSpk.closed.Load() != 1 {
		t.Fatalf("slave AirPlay close count=%d, want 1", diningSpk.closed.Load())
	}

	// Ungroup Dining Room -> AirPlay must be recreated cleanly (a new SpeakerHandle instance).
	soap.mu.Lock()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
		<ZoneGroup Coordinator="RINCON_DINING"><ZoneGroupMember UUID="RINCON_DINING" ZoneName="Dining Room"/></ZoneGroup>
	</ZoneGroups>`
	soap.mu.Unlock()
	if err := m.SyncDeviceTopology(context.Background(), dining.UDN); err != nil {
		t.Fatalf("SyncDeviceTopology ungroup: %v", err)
	}
	diningSpk2 := factory.byName["Dining Room+"]
	if diningSpk2 == diningSpk || diningSpk2.closed.Load() != 0 {
		t.Fatal("expected new AirPlay speaker instance after ungrouping")
	}

	// 2. NO_MEDIA_PRESENT with ExpectStop=false notifies AirPlay Stop; ExpectStop=true does NOT.
	dev := m.getDevice(office.UDN)
	dev.mu.Lock()
	dev.State = "PLAYING"
	dev.RaopState = raop.EventPlay
	dev.ExpectStop = true
	dev.mu.Unlock()
	if stopped := m.HandleTransportState(office.UDN, "NO_MEDIA_PRESENT"); stopped {
		t.Fatal("NO_MEDIA_PRESENT with ExpectStop=true should NOT notify RAOP Stop")
	}
	officeSpk := factory.byName["Office+"]
	if officeSpk.stops.Load() != 0 {
		t.Fatalf("office stops=%d, want 0", officeSpk.stops.Load())
	}

	dev.mu.Lock()
	dev.State = "PLAYING"
	dev.RaopState = raop.EventPlay
	dev.ExpectStop = false
	dev.mu.Unlock()
	if stopped := m.HandleTransportState(office.UDN, "NO_MEDIA_PRESENT"); !stopped || officeSpk.stops.Load() != 1 {
		t.Fatalf("NO_MEDIA_PRESENT with ExpectStop=false should notify RAOP Stop (stopped=%v count=%d)", stopped, officeSpk.stops.Load())
	}

	// 3. Repeated ssdp:byebye while leaving must be idempotent (no panic/double-close).
	m.HandleSSDPByeBye(fmt.Sprintf("%s::urn:schemas-upnp-org:device:ZonePlayer:1", dining.UDN))
	m.HandleSSDPByeBye(fmt.Sprintf("%s::urn:schemas-upnp-org:device:ZonePlayer:1", dining.UDN))
	if m.HasDevice(dining.UDN) {
		t.Fatal("expected Dining Room to be removed after byebye")
	}
	if diningSpk2.closed.Load() != 1 {
		t.Fatalf("expected single Close() on repeated byebye, got %d", diningSpk2.closed.Load())
	}

	// 4. SSDP presence timeout fallback: reachable description keeps device alive; unreachable evicts.
	clockMu.Lock()
	now = now.Add(200 * time.Second)
	clockMu.Unlock()

	probeMu.Lock()
	probeReachable[office.DescURL] = true
	probeMu.Unlock()
	m.CheckPresence(context.Background(), 120*time.Second)
	if !m.HasDevice(office.UDN) {
		t.Fatal("expected reachable device to survive CheckPresence fallback")
	}

	clockMu.Lock()
	now = now.Add(200 * time.Second)
	clockMu.Unlock()
	probeMu.Lock()
	probeReachable[office.DescURL] = false
	probeMu.Unlock()
	m.CheckPresence(context.Background(), 120*time.Second)
	if m.HasDevice(office.UDN) {
		t.Fatal("expected unreachable device to be evicted after CheckPresence timeout")
	}
}

func TestManager_DualStackProtocolSelectionAndEventAdapter(t *testing.T) {
	cfg := config.Default()
	cfg.Common.Protocol = config.ProtocolAirPlay1
	ap2 := config.ProtocolAirPlay2
	cfg.UpsertDevice(config.DeviceConfig{
		UDN:      "uuid:RINCON_DINING",
		Protocol: &ap2,
	})

	soap := newMockSOAP()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
		<ZoneGroup Coordinator="RINCON_DINING"><ZoneGroupMember UUID="RINCON_DINING" ZoneName="Dining Room"/></ZoneGroup>
	</ZoneGroups>`

	factory := newMockSpeakerFactory()
	m, err := NewManager(Options{
		Config:         cfg,
		HostIP:         net.ParseIP("127.0.0.1"),
		SOAP:           soap,
		SpeakerFactory: factory,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "10.0.0.10")
	dining := makeSonosInfo("RINCON_DINING", "Dining Room", "10.0.0.11")
	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("add Office: %v", err)
	}
	if err := m.AddOrUpdateDevice(context.Background(), dining); err != nil {
		t.Fatalf("add Dining: %v", err)
	}

	factory.mu.Lock()
	officeProto := factory.protoByName["Office+"]
	diningProto := factory.protoByName["Dining Room+"]
	factory.mu.Unlock()
	if officeProto != config.ProtocolAirPlay1 || diningProto != config.ProtocolAirPlay2 {
		t.Fatalf("unexpected protocols: office=%q dining=%q", officeProto, diningProto)
	}

	// Verify adaptAirPlay2Event maps all 7 event types accurately.
	var got []raop.Event
	adapt := adaptAirPlay2Event(func(ev raop.Event) {
		got = append(got, ev)
	})
	adapt(airplay2.Event{Type: airplay2.EventStream, HTTPPort: 8001})
	adapt(airplay2.Event{Type: airplay2.EventPlay, HTTPPort: 8001})
	adapt(airplay2.Event{Type: airplay2.EventFlush})
	adapt(airplay2.Event{Type: airplay2.EventPause})
	adapt(airplay2.Event{Type: airplay2.EventStop})
	adapt(airplay2.Event{Type: airplay2.EventVolume, Volume: 0.75})
	adapt(airplay2.Event{Type: airplay2.EventMetadata, Metadata: dmap.Metadata{Title: "Song", Artist: "Artist", Album: "Album"}})

	if len(got) != 7 {
		t.Fatalf("mapped event count = %d, want 7", len(got))
	}
	if got[1].Type != raop.EventPlay || got[1].HTTPPort != 8001 ||
		got[5].Type != raop.EventVolume || got[5].Volume != 0.75 ||
		got[6].Type != raop.EventMetadata || got[6].Metadata.Title != "Song" {
		t.Fatalf("unexpected mapped events: %+v", got)
	}

	// Verify airplay2SpeakerHandle nil-event-channel safety and Close cleanup.
	srv, err := airplay2.NewServer(airplay2.ServerConfig{
		Host: net.IPv4(127, 0, 0, 1),
		MAC:  [6]byte{0xbb, 0xbb, 0, 0, 0, 1},
		Name: "TestAP2",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := &airplay2SpeakerHandle{srv: srv}
	if h.Port() == 0 {
		t.Fatal("expected non-zero AirPlay 2 speaker port")
	}
	h.NotifyPlay()
	h.NotifyPause()
	h.NotifyStop()
	h.NotifyVolume(0.4)
	if v := srv.CurrentVolume(); v < 0.39 || v > 0.41 {
		t.Fatalf("CurrentVolume = %v, want 0.4", v)
	}
	h.Close()
}

func TestManager_PlayStartGraceAndConfirm(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	soap := newMockSOAP()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
	</ZoneGroups>`
	factory := newMockSpeakerFactory()
	cfg := config.Default()
	m, err := NewManager(Options{
		Config:         cfg,
		HostIP:         net.ParseIP("127.0.0.1"),
		SOAP:           soap,
		SpeakerFactory: factory,
		Now:            clock,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("Add Office: %v", err)
	}
	spk := factory.byName["Office+"]
	dev := m.getDevice(office.UDN)

	// Start playback -> sets PlayStartedAt and bumps PlayEpoch.
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8001})
	dev.mu.Lock()
	epoch1 := dev.PlayEpoch
	dev.mu.Unlock()
	if epoch1 == 0 {
		t.Fatal("expected PlayEpoch to increment on EventPlay")
	}

	// STOPPED and NO_MEDIA_PRESENT within playStartGrace must be ignored.
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); stopped || spk.stops.Load() != 0 {
		t.Fatalf("STOPPED within grace must not notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}
	advance(playStartGrace - time.Millisecond)
	if stopped := m.HandleTransportState(office.UDN, "NO_MEDIA_PRESENT"); stopped || spk.stops.Load() != 0 {
		t.Fatalf("NO_MEDIA_PRESENT within grace must not notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}

	// PLAYING clears PlayStartedAt so a subsequent STOPPED notifies immediately.
	m.HandleTransportState(office.UDN, "PLAYING")
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); !stopped || spk.stops.Load() != 1 {
		t.Fatalf("STOPPED after PLAYING must notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}

	// If PLAYING never arrives, STOPPED once playStartGrace elapses notifies stop.
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8002})
	dev.mu.Lock()
	epoch2 := dev.PlayEpoch
	dev.mu.Unlock()
	if epoch2 <= epoch1 {
		t.Fatalf("expected PlayEpoch to advance on second EventPlay (%d <= %d)", epoch2, epoch1)
	}
	advance(playStartGrace)
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); !stopped || spk.stops.Load() != 2 {
		t.Fatalf("STOPPED after grace timeout must notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}

	// EventStop clears PlayStartedAt and increments PlayEpoch.
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8003})
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventStop})
	dev.mu.Lock()
	epoch3 := dev.PlayEpoch
	started := dev.PlayStartedAt
	dev.mu.Unlock()
	if epoch3 <= epoch2 || !started.IsZero() {
		t.Fatalf("expected EventStop to bump PlayEpoch (%d > %d) and clear PlayStartedAt (%v)", epoch3, epoch2, started)
	}
}

func TestManager_HandleTransportState_ConcurrentGraceRace(t *testing.T) {
	soap := newMockSOAP()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
	</ZoneGroups>`
	factory := newMockSpeakerFactory()
	dbgLogger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	m, err := NewManager(Options{
		Config:         config.Default(),
		HostIP:         net.ParseIP("127.0.0.1"),
		Logger:         dbgLogger,
		SOAP:           soap,
		SpeakerFactory: factory,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("Add Office: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		evTypes := []raop.EventType{raop.EventPlay, raop.EventPause, raop.EventFlush, raop.EventStop}
		for i := 0; i < 200; i++ {
			m.HandleRAOPEvent(office.UDN, raop.Event{Type: evTypes[i%len(evTypes)], HTTPPort: 8001})
		}
	}()
	go func() {
		defer wg.Done()
		states := []string{"STOPPED", "NO_MEDIA_PRESENT", "PLAYING", "PAUSED_PLAYBACK"}
		for i := 0; i < 200; i++ {
			m.HandleTransportState(office.UDN, states[i%len(states)])
		}
	}()
	wg.Wait()
}

func TestManager_PollerDropsStalePollOnPlayEpochAndInFlight(t *testing.T) {
	t.Run("PlayEpochMismatch", func(t *testing.T) {
		entered1 := make(chan struct{})
		entered2 := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		soap := newMockSOAP()
		soap.zoneXML = `<ZoneGroups>
			<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
		</ZoneGroups>`
		soap.onGetTransportInfo = func(ctx context.Context) (string, error) {
			switch calls.Add(1) {
			case 1:
				close(entered1)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				return "STOPPED", nil
			case 2:
				close(entered2)
			}
			return "PLAYING", nil
		}

		factory := newMockSpeakerFactory()
		m, err := NewManager(Options{
			Config:         config.Default(),
			HostIP:         net.ParseIP("127.0.0.1"),
			SOAP:           soap,
			SpeakerFactory: factory,
			DisableNetwork: true,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer m.Stop()

		office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
		if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
			t.Fatalf("Add Office: %v", err)
		}
		dev := m.getDevice(office.UDN)
		spk := factory.byName["Office+"]

		m.startDevicePoller(dev)
		m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8001})
		// Clear PlayStartedAt so playStartGrace cannot mask a stale STOPPED poll.
		m.HandleTransportState(office.UDN, "PLAYING")

		select {
		case <-entered1:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for poll #1 to enter GetTransportInfo")
		}

		// Advance PlayEpoch while poll #1 is blocked, drain the queue, and clear PlayStartedAt again.
		m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventFlush})
		m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8002})
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && dev.Queue.InFlight() {
			time.Sleep(5 * time.Millisecond)
		}
		if dev.Queue.InFlight() {
			t.Fatal("expected action queue to drain before releasing stale poll")
		}
		m.HandleTransportState(office.UDN, "PLAYING")

		close(release)
		select {
		case <-entered2:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for poll #2 after releasing stale poll #1")
		}

		if spk.stops.Load() != 0 {
			t.Fatalf("stale STOPPED poll must not notify AirPlay stop, got %d", spk.stops.Load())
		}
		dev.mu.Lock()
		state := dev.State
		dev.mu.Unlock()
		if state != "PLAYING" {
			t.Fatalf("expected dev.State=PLAYING after stale poll dropped, got %q", state)
		}
	})

	t.Run("QueueInFlight", func(t *testing.T) {
		entered1 := make(chan struct{})
		entered2 := make(chan struct{})
		release := make(chan struct{})
		returned := make(chan struct{})
		blockQ := make(chan struct{})
		var calls atomic.Int32

		soap := newMockSOAP()
		soap.zoneXML = `<ZoneGroups>
			<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
		</ZoneGroups>`
		soap.onGetTransportInfo = func(ctx context.Context) (string, error) {
			switch calls.Add(1) {
			case 1:
				close(entered1)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				close(returned)
				return "STOPPED", nil
			case 2:
				close(entered2)
			}
			return "PLAYING", nil
		}

		factory := newMockSpeakerFactory()
		m, err := NewManager(Options{
			Config:         config.Default(),
			HostIP:         net.ParseIP("127.0.0.1"),
			SOAP:           soap,
			SpeakerFactory: factory,
			DisableNetwork: true,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer m.Stop()

		office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
		if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
			t.Fatalf("Add Office: %v", err)
		}
		dev := m.getDevice(office.UDN)
		spk := factory.byName["Office+"]

		m.startDevicePoller(dev)
		m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8001})
		m.HandleTransportState(office.UDN, "PLAYING") // disable playStartGrace

		select {
		case <-entered1:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for poll #1 to enter GetTransportInfo")
		}

		// Keep PlayEpoch unchanged, but hold an action in-flight on dev.Queue while poll #1 returns.
		qStarted := make(chan struct{})
		dev.Queue.Enqueue(func(ctx context.Context) error {
			close(qStarted)
			select {
			case <-blockQ:
			case <-ctx.Done():
			}
			return nil
		})
		select {
		case <-qStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for queued action to start")
		}

		close(release)
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for poll #1 to return")
		}
		time.Sleep(20 * time.Millisecond)
		close(blockQ)

		select {
		case <-entered2:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for poll #2 after releasing in-flight action")
		}

		if spk.stops.Load() != 0 {
			t.Fatalf("stale STOPPED poll during Queue.InFlight must not notify stop, got %d", spk.stops.Load())
		}
		dev.mu.Lock()
		state := dev.State
		dev.mu.Unlock()
		if state != "PLAYING" {
			t.Fatalf("expected dev.State=PLAYING after in-flight poll dropped, got %q", state)
		}
	})
}

func TestManager_GraceInteractionWithEventPauseAndPausedPlayback(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	soap := newMockSOAP()
	soap.zoneXML = `<ZoneGroups>
		<ZoneGroup Coordinator="RINCON_OFFICE"><ZoneGroupMember UUID="RINCON_OFFICE" ZoneName="Office"/></ZoneGroup>
	</ZoneGroups>`
	factory := newMockSpeakerFactory()
	m, err := NewManager(Options{
		Config:         config.Default(),
		HostIP:         net.ParseIP("127.0.0.1"),
		SOAP:           soap,
		SpeakerFactory: factory,
		Now:            clock,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer m.Stop()

	office := makeSonosInfo("RINCON_OFFICE", "Office", "192.168.86.250")
	if err := m.AddOrUpdateDevice(context.Background(), office); err != nil {
		t.Fatalf("Add Office: %v", err)
	}
	dev := m.getDevice(office.UDN)
	spk := factory.byName["Office+"]

	// (a) EventPlay -> EventPause -> STOPPED both inside and after playStartGrace never notifies stop.
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8001})
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPause})
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); stopped || spk.stops.Load() != 0 {
		t.Fatalf("STOPPED after EventPause inside grace must not notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}
	advance(playStartGrace + time.Second)
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); stopped || spk.stops.Load() != 0 {
		t.Fatalf("STOPPED after EventPause past grace must not notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}

	// (b) EventPlay -> PAUSED_PLAYBACK inside playStartGrace notifies pause once and clears PlayStartedAt.
	m.HandleRAOPEvent(office.UDN, raop.Event{Type: raop.EventPlay, HTTPPort: 8002})
	m.HandleTransportState(office.UDN, "PAUSED_PLAYBACK")
	if spk.pauses.Load() != 1 {
		t.Fatalf("expected NotifyPause once on PAUSED_PLAYBACK, got %d", spk.pauses.Load())
	}
	dev.mu.Lock()
	started := dev.PlayStartedAt
	dev.mu.Unlock()
	if !started.IsZero() {
		t.Fatalf("expected PAUSED_PLAYBACK to clear PlayStartedAt, got %v", started)
	}
	if stopped := m.HandleTransportState(office.UDN, "STOPPED"); stopped || spk.stops.Load() != 0 {
		t.Fatalf("STOPPED after PAUSED_PLAYBACK must not notify stop (stopped=%v count=%d)", stopped, spk.stops.Load())
	}
}
