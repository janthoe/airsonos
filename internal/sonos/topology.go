package sonos

import (
	"encoding/xml"
	"fmt"
	"strings"
)

// KnownDevice maps a discovered UDN for topology coordinator matching.
type KnownDevice struct {
	UDN     string
	Running bool
}

type xmlZoneGroupState struct {
	Groups []xmlZoneGroup `xml:"ZoneGroups>ZoneGroup"`
}

type xmlZoneGroup struct {
	Coordinator string               `xml:"Coordinator,attr"`
	Members     []xmlZoneGroupMember `xml:"ZoneGroupMember"`
}

type xmlZoneGroupMember struct {
	UUID     string `xml:"UUID,attr"`
	ZoneName string `xml:"ZoneName,attr"`
}

// StripUUIDPrefix strips a leading case-insensitive "uuid:" prefix from a UDN.
func StripUUIDPrefix(udn string) string {
	s := strings.TrimSpace(udn)
	if len(s) >= 5 && strings.EqualFold(s[:5], "uuid:") {
		return s[5:]
	}
	return s
}

// ParseZoneGroupState resolves the coordinator for myUDN from ZoneGroupState XML.
// Matches C mr_util.c semantics:
//   - Only the coordinator of the group myUDN belongs to can be my master.
//   - If myUDN is the coordinator, returns masterUDN="" and isSlave=false.
//   - If myUDN is a slave and the coordinator is present in known (Running), returns coordinator's UDN and isSlave=true.
//   - If myUDN is a slave but its coordinator is not yet discovered, returns masterUDN=myUDN and isSlave=true.
//   - If myUDN is absent from all groups, treats as standalone (masterUDN="", isSlave=false).
func ParseZoneGroupState(stateXML string, myUDN string, known []KnownDevice) (masterUDN string, zoneName string, isSlave bool, err error) {
	if strings.TrimSpace(stateXML) == "" {
		return "", "", false, nil
	}

	var parsed xmlZoneGroupState
	if err := xml.Unmarshal([]byte(stateXML), &parsed); err != nil || len(parsed.Groups) == 0 {
		// Some Sonos responses wrap ZoneGroup directly inside <ZoneGroups> without outer <ZoneGroupState>.
		var direct struct {
			Groups []xmlZoneGroup `xml:"ZoneGroup"`
		}
		if err2 := xml.Unmarshal([]byte(stateXML), &direct); err2 != nil {
			return "", "", false, fmt.Errorf("parse ZoneGroupState: %w", err)
		}
		parsed.Groups = direct.Groups
	}

	myUUID := StripUUIDPrefix(myUDN)
	inGroup := false
	done := false

	for _, g := range parsed.Groups {
		if inGroup {
			break
		}
		coord := strings.TrimSpace(g.Coordinator)
		for _, m := range g.Members {
			if strings.EqualFold(strings.TrimSpace(m.UUID), myUUID) {
				inGroup = true
				if m.ZoneName != "" {
					zoneName = m.ZoneName
				}
				break
			}
		}

		if inGroup && coord != "" {
			if strings.EqualFold(myUUID, coord) {
				done = true
			} else {
				for _, k := range known {
					if !k.Running {
						continue
					}
					if strings.EqualFold(StripUUIDPrefix(k.UDN), coord) || strings.Contains(strings.ToLower(k.UDN), strings.ToLower(coord)) {
						masterUDN = k.UDN
						isSlave = true
						done = true
						break
					}
				}
			}
		}
	}

	if !done && inGroup {
		// Slave whose coordinator has not been discovered yet.
		masterUDN = myUDN
		isSlave = true
	}

	return masterUDN, zoneName, isSlave, nil
}

// CalcGroupVolume computes the floating-point mean volume across valid (>= 0) group members.
// Returns -1 if no valid volumes are available.
func CalcGroupVolume(volumes []float64) float64 {
	var sum float64
	var n int
	for _, v := range volumes {
		if v < 0 {
			continue
		}
		sum += v
		n++
	}
	if n == 0 {
		return -1
	}
	return sum / float64(n)
}

// ScaleGroupVolumes computes per-member target volumes when AirPlay sends normalized volume [0..1].
// Keeps float64 precision in memberVolumes so quiet members do not stick at 0.
func ScaleGroupVolumes(memberVolumes []float64, raopVol float64, maxVolume int) []float64 {
	if raopVol < 0 {
		raopVol = 0
	} else if raopVol > 1 {
		raopVol = 1
	}
	if maxVolume < 0 {
		maxVolume = 0
	} else if maxVolume > 100 {
		maxVolume = 100
	}

	groupVol := CalcGroupVolume(memberVolumes)
	out := make([]float64, len(memberVolumes))

	if groupVol <= 0 {
		target := raopVol * float64(maxVolume)
		for i, v := range memberVolumes {
			if v < 0 {
				out[i] = v
				continue
			}
			out[i] = target
		}
		return out
	}

	ratio := (raopVol * float64(maxVolume)) / groupVol
	for i, v := range memberVolumes {
		if v < 0 {
			out[i] = v
			continue
		}
		scaled := v * ratio
		if scaled > float64(maxVolume) {
			scaled = float64(maxVolume)
		}
		out[i] = scaled
	}
	return out
}
