package sonos

import (
	"strings"
	"testing"
)

const validSonosS2XML = `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:ZonePlayer:1</deviceType>
    <friendlyName>192.168.86.250 - Sonos Play:3</friendlyName>
    <modelName>Sonos Play:3</modelName>
    <roomName>Office</roomName>
    <swGen>2</swGen>
    <displayVersion>17.2.4</displayVersion>
    <UDN>uuid:RINCON_5CAAFD53117001400</UDN>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:ZoneGroupTopology:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:ZoneGroupTopology</serviceId>
        <controlURL>/ZoneGroupTopology/Control</controlURL>
        <eventSubURL>/ZoneGroupTopology/Event</eventSubURL>
      </service>
    </serviceList>
    <deviceList>
      <device>
        <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
        <friendlyName>Office - Sonos Play:3 Media Renderer</friendlyName>
        <UDN>uuid:RINCON_5CAAFD53117001400_MR</UDN>
        <serviceList>
          <service>
            <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
            <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
            <controlURL>/MediaRenderer/AVTransport/Control</controlURL>
            <eventSubURL>/MediaRenderer/AVTransport/Event</eventSubURL>
          </service>
          <service>
            <serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType>
            <serviceId>urn:upnp-org:serviceId:RenderingControl</serviceId>
            <controlURL>/MediaRenderer/RenderingControl/Control</controlURL>
            <eventSubURL>/MediaRenderer/RenderingControl/Event</eventSubURL>
          </service>
        </serviceList>
      </device>
    </deviceList>
  </device>
</root>`

func TestParseDescriptionXML_S2GateBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		xml     string
		loc     string
		wantErr bool
		wantSw  int
	}{
		{
			name:    "valid Sonos S2 swGen=2",
			xml:     validSonosS2XML,
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: false,
			wantSw:  2,
		},
		{
			name:    "valid Sonos S2 swGen=3",
			xml:     strings.ReplaceAll(validSonosS2XML, "<swGen>2</swGen>", "<swGen>3</swGen>"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: false,
			wantSw:  3,
		},
		{
			name:    "reject Sonos S1 swGen=1",
			xml:     strings.ReplaceAll(validSonosS2XML, "<swGen>2</swGen>", "<swGen>1</swGen>"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject swGen=0",
			xml:     strings.ReplaceAll(validSonosS2XML, "<swGen>2</swGen>", "<swGen>0</swGen>"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject non-numeric swGen",
			xml:     strings.ReplaceAll(validSonosS2XML, "<swGen>2</swGen>", "<swGen>two</swGen>"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject missing swGen (Philips Hue Bridge)",
			xml:     `<?xml version="1.0"?><root><device><deviceType>urn:schemas-upnp-org:device:Basic:1</deviceType><modelName>Philips hue bridge 2015</modelName><UDN>uuid:hue-1</UDN></device></root>`,
			loc:     "http://192.168.86.123:80/description.xml",
			wantErr: true,
		},
		{
			name:    "reject Sonos Bridge/Boost without MediaRenderer",
			xml:     strings.ReplaceAll(validSonosS2XML, "urn:schemas-upnp-org:device:MediaRenderer:1", "urn:schemas-upnp-org:device:ZoneBridge:1"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject missing AVTransport",
			xml:     strings.ReplaceAll(validSonosS2XML, "urn:schemas-upnp-org:service:AVTransport:1", "urn:schemas-upnp-org:service:Other:1"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject missing RenderingControl",
			xml:     strings.ReplaceAll(validSonosS2XML, "urn:schemas-upnp-org:service:RenderingControl:1", "urn:schemas-upnp-org:service:Other:1"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
		{
			name:    "reject missing ZoneGroupTopology",
			xml:     strings.ReplaceAll(validSonosS2XML, "urn:schemas-upnp-org:service:ZoneGroupTopology:1", "urn:schemas-upnp-org:service:Other:1"),
			loc:     "http://192.168.86.250:1400/xml/device_description.xml",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info, err := ParseDescriptionXML([]byte(tc.xml), tc.loc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if info.SwGen != tc.wantSw {
				t.Errorf("SwGen=%d want %d", info.SwGen, tc.wantSw)
			}
			if info.AVTransport.ControlURL != "http://192.168.86.250:1400/MediaRenderer/AVTransport/Control" {
				t.Errorf("unexpected AVTransport controlURL: %q", info.AVTransport.ControlURL)
			}
			if info.Topology.ControlURL != "http://192.168.86.250:1400/ZoneGroupTopology/Control" {
				t.Errorf("unexpected Topology controlURL: %q", info.Topology.ControlURL)
			}
		})
	}
}

func TestParseDescriptionXML_URLBaseAndAbsoluteURLs(t *testing.T) {
	// With URLBase pointing to another port and an absolute controlURL overriding base.
	xmlWithBase := strings.Replace(validSonosS2XML, "<device>", "<URLBase>http://10.0.0.5:1400/</URLBase><device>", 1)
	xmlWithBase = strings.Replace(xmlWithBase, "/ZoneGroupTopology/Control", "http://10.0.0.9:1400/ZGT/Control", 1)

	info, err := ParseDescriptionXML([]byte(xmlWithBase), "http://192.168.86.250:1400/xml/device_description.xml")
	if err != nil {
		t.Fatal(err)
	}
	if info.AVTransport.ControlURL != "http://10.0.0.5:1400/MediaRenderer/AVTransport/Control" {
		t.Errorf("expected URLBase-resolved AVTransport URL, got %q", info.AVTransport.ControlURL)
	}
	if info.Topology.ControlURL != "http://10.0.0.9:1400/ZGT/Control" {
		t.Errorf("expected absolute Topology URL preserved, got %q", info.Topology.ControlURL)
	}
}

func TestParseSSDPMessageBoundaries(t *testing.T) {
	searchResp := "HTTP/1.1 200 OK\r\nLOCATION: http://192.168.86.250:1400/xml/device_description.xml\r\nST: urn:schemas-upnp-org:device:ZonePlayer:1\r\nUSN: uuid:RINCON_123::urn:schemas-upnp-org:device:ZonePlayer:1\r\n\r\n"
	ev, ok := ParseSSDPMessage([]byte(searchResp))
	if !ok || ev.Type != SSDPDiscovery || ev.UDN != "uuid:RINCON_123" {
		t.Fatalf("unexpected search parse: ok=%v ev=%+v", ok, ev)
	}

	groupResp := "HTTP/1.1 200 OK\r\nLOCATION: http://192.168.86.250:1400/xml/group_description.xml\r\nUSN: uuid:RINCON_GRP\r\n\r\n"
	ev, ok = ParseSSDPMessage([]byte(groupResp))
	if !ok || ev.Type != SSDPGroupUpdate {
		t.Fatalf("expected SSDPGroupUpdate, got ok=%v ev=%+v", ok, ev)
	}

	bye := "NOTIFY * HTTP/1.1\r\nNTS: ssdp:byebye\r\nUSN: uuid:RINCON_123::upnp:rootdevice\r\n\r\n"
	ev, ok = ParseSSDPMessage([]byte(bye))
	if !ok || ev.Type != SSDPByeBye || ev.UDN != "uuid:RINCON_123" {
		t.Fatalf("expected SSDPByeBye, got ok=%v ev=%+v", ok, ev)
	}

	// Missing LOCATION on HTTP 200 should be ignored.
	if _, ok := ParseSSDPMessage([]byte("HTTP/1.1 200 OK\r\nUSN: uuid:X\r\n\r\n")); ok {
		t.Fatalf("expected empty LOCATION to be ignored")
	}
}
