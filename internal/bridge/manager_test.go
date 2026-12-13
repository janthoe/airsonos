package bridge

import (
	"context"
	"errors"
	"fmt"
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
	zoneXML   string
	zoneErr   error
	playCount int
	stopCount int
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

func (s *mockSOAP) GetTransportInfo(context.Context, sonos.ServiceInfo) (string, error) {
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
