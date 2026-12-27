package bridge

import (
	"log/slog"
	"net"
	"strings"

	"airsonos/internal/airplay2"
	"airsonos/internal/config"
	"airsonos/internal/mdns"
	"airsonos/internal/raop"
)

type liveSpeakerFactory struct {
	pub        *mdns.Publisher
	ffmpegPath string
	logger     *slog.Logger
}

type liveSpeakerHandle struct {
	srv  *raop.Server
	mdns *mdns.Handle
}

type airplay2SpeakerHandle struct {
	srv  *airplay2.Server
	mdns *mdns.DualHandle
}

func (f *liveSpeakerFactory) StartSpeaker(hostIP net.IP, portBase, portRange uint16, devCfg config.CommonConfig, mac [6]byte, name, model string, onEvent func(raop.Event)) (SpeakerHandle, error) {
	if strings.EqualFold(devCfg.Protocol, config.ProtocolAirPlay2) {
		features, apModel := mdns.AirPlay2IdentityForIcon(devCfg.Icon, model)
		srv, err := airplay2.NewServer(airplay2.ServerConfig{
			Host:                hostIP,
			MAC:                 mac,
			Name:                name,
			Model:               apModel,
			Features:            features,
			Codec:               devCfg.Codec,
			Drift:               devCfg.Drift,
			Flush:               devCfg.Flush,
			Latencies:           devCfg.Latency,
			FFmpegPath:          f.ffmpegPath,
			PortBase:            portBase,
			PortRange:           portRange,
			Logger:              f.logger,
			TimingFactory:       airplay2.NewNTPResponder,
			EventChannelFactory: airplay2.NewEventChannel,
			AudioSessionFactory: airplay2.NewAudioSession,
			OnEvent:             adaptAirPlay2Event(onEvent),
		})
		if err != nil {
			return nil, err
		}
		dh, err := f.pub.RegisterAirPlay2(srv.MDNSConfig(), srv.Port())
		if err != nil {
			srv.Close()
			return nil, err
		}
		return &airplay2SpeakerHandle{srv: srv, mdns: dh}, nil
	}

	srv, err := raop.NewServer(raop.ServerConfig{
		Host:           hostIP,
		MAC:            mac,
		Codec:          devCfg.Codec,
		Drift:          devCfg.Drift,
		Flush:          devCfg.Flush,
		Latencies:      devCfg.Latency,
		PortBase:       portBase,
		PortRange:      portRange,
		Logger:         f.logger,
		OnEvent:        onEvent,
		SessionFactory: raop.NewStreamSession,
	})
	if err != nil {
		return nil, err
	}
	h, err := f.pub.RegisterRAOP(mac, name, model, srv.Port())
	if err != nil {
		srv.Close()
		return nil, err
	}
	return &liveSpeakerHandle{srv: srv, mdns: h}, nil
}

func adaptAirPlay2Event(onEvent func(raop.Event)) func(airplay2.Event) {
	if onEvent == nil {
		return nil
	}
	return func(ev airplay2.Event) {
		var mapped raop.EventType
		switch ev.Type {
		case airplay2.EventStream:
			mapped = raop.EventStream
		case airplay2.EventPlay:
			mapped = raop.EventPlay
		case airplay2.EventFlush:
			mapped = raop.EventFlush
		case airplay2.EventPause:
			mapped = raop.EventPause
		case airplay2.EventStop:
			mapped = raop.EventStop
		case airplay2.EventVolume:
			mapped = raop.EventVolume
		case airplay2.EventMetadata:
			mapped = raop.EventMetadata
		default:
			return
		}
		onEvent(raop.Event{
			Type:     mapped,
			HTTPPort: ev.HTTPPort,
			Volume:   ev.Volume,
			Metadata: ev.Metadata,
		})
	}
}

func (h *liveSpeakerHandle) Port() uint16              { return h.srv.Port() }
func (h *liveSpeakerHandle) NotifyPlay()               { _ = h.srv.DACP().SendPlay() }
func (h *liveSpeakerHandle) NotifyPause()              { _ = h.srv.DACP().SendPause() }
func (h *liveSpeakerHandle) NotifyStop()               { _ = h.srv.DACP().SendStop() }
func (h *liveSpeakerHandle) NotifyVolume(norm float64) { _ = h.srv.DACP().SendVolume(norm) }
func (h *liveSpeakerHandle) Close() {
	if h.mdns != nil {
		h.mdns.Unregister()
	}
	if h.srv != nil {
		h.srv.Close()
	}
}

func (h *airplay2SpeakerHandle) Port() uint16 { return h.srv.Port() }
func (h *airplay2SpeakerHandle) NotifyPlay() {
	if ev := h.srv.EventChannel(); ev != nil {
		_ = ev.SendPlay()
	}
}
func (h *airplay2SpeakerHandle) NotifyPause() {
	if ev := h.srv.EventChannel(); ev != nil {
		_ = ev.SendPause()
	}
}
func (h *airplay2SpeakerHandle) NotifyStop() {
	if ev := h.srv.EventChannel(); ev != nil {
		_ = ev.SendStop()
	}
}
func (h *airplay2SpeakerHandle) NotifyVolume(norm float64) {
	h.srv.SetCurrentVolume(norm)
	if ev := h.srv.EventChannel(); ev != nil {
		_ = ev.SendVolume(norm)
	}
}
func (h *airplay2SpeakerHandle) Close() {
	if h.mdns != nil {
		h.mdns.Unregister()
	}
	if h.srv != nil {
		h.srv.Close()
	}
}
