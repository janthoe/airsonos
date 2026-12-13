package sonos

import (
	"math"
	"testing"
)

func TestParseZoneGroupState_Boundaries(t *testing.T) {
	multiGroupXML := `<ZoneGroupState><ZoneGroups>
  <ZoneGroup Coordinator="RINCON_COORD_A" ID="RINCON_COORD_A:1">
    <ZoneGroupMember UUID="RINCON_COORD_A" ZoneName="Kitchen"/>
    <ZoneGroupMember UUID="RINCON_SLAVE_A" ZoneName="Dining Room"/>
  </ZoneGroup>
  <ZoneGroup Coordinator="RINCON_COORD_B" ID="RINCON_COORD_B:2">
    <ZoneGroupMember UUID="RINCON_COORD_B" ZoneName="Office"/>
    <ZoneGroupMember UUID="RINCON_SLAVE_B" ZoneName="Bedroom"/>
  </ZoneGroup>
</ZoneGroups></ZoneGroupState>`

	knownBoth := []KnownDevice{
		{UDN: "uuid:RINCON_COORD_A", Running: true},
		{UDN: "uuid:RINCON_SLAVE_A", Running: true},
		{UDN: "uuid:RINCON_COORD_B", Running: true},
		{UDN: "uuid:RINCON_SLAVE_B", Running: true},
	}

	t.Run("coordinator of own group", func(t *testing.T) {
		master, name, isSlave, err := ParseZoneGroupState(multiGroupXML, "uuid:RINCON_COORD_B", knownBoth)
		if err != nil || isSlave || master != "" || name != "Office" {
			t.Fatalf("got (%q,%q,%v,%v)", master, name, isSlave, err)
		}
	})

	t.Run("slave matches own group coordinator not unrelated coordinator", func(t *testing.T) {
		// Even though RINCON_COORD_A appears earlier in XML, SLAVE_B must resolve to COORD_B.
		master, name, isSlave, err := ParseZoneGroupState(multiGroupXML, "uuid:rincon_slave_b", knownBoth)
		if err != nil || !isSlave || master != "uuid:RINCON_COORD_B" || name != "Bedroom" {
			t.Fatalf("got (%q,%q,%v,%v)", master, name, isSlave, err)
		}
	})

	t.Run("slave discovered before its coordinator assigns self placeholder", func(t *testing.T) {
		// COORD_A is running, COORD_B is NOT discovered yet -> SLAVE_B must NOT latch onto COORD_A!
		onlyCoordA := []KnownDevice{
			{UDN: "uuid:RINCON_COORD_A", Running: true},
			{UDN: "uuid:RINCON_SLAVE_B", Running: true},
		}
		master, _, isSlave, err := ParseZoneGroupState(multiGroupXML, "uuid:RINCON_SLAVE_B", onlyCoordA)
		if err != nil || !isSlave || master != "uuid:RINCON_SLAVE_B" {
			t.Fatalf("expected self placeholder for undiscovered coordinator, got (%q,%v,%v)", master, isSlave, err)
		}
	})

	t.Run("player absent from all groups treated as standalone", func(t *testing.T) {
		master, _, isSlave, err := ParseZoneGroupState(multiGroupXML, "uuid:RINCON_ISOLATED", knownBoth)
		if err != nil || isSlave || master != "" {
			t.Fatalf("expected standalone, got (%q,%v,%v)", master, isSlave, err)
		}
	})

	t.Run("empty state treated as standalone", func(t *testing.T) {
		master, _, isSlave, err := ParseZoneGroupState("", "uuid:RINCON_1", nil)
		if err != nil || isSlave || master != "" {
			t.Fatalf("expected standalone, got (%q,%v,%v)", master, isSlave, err)
		}
	})
}

func TestCalcAndScaleGroupVolumeBoundaries(t *testing.T) {
	if got := CalcGroupVolume(nil); got != -1 {
		t.Fatalf("empty CalcGroupVolume=%v want -1", got)
	}
	if got := CalcGroupVolume([]float64{-1, -1}); got != -1 {
		t.Fatalf("all-negative CalcGroupVolume=%v want -1", got)
	}
	if got := CalcGroupVolume([]float64{0, 0}); got != 0 {
		t.Fatalf("zero CalcGroupVolume=%v want 0", got)
	}
	if got := CalcGroupVolume([]float64{100, -1, 100}); got != 100 {
		t.Fatalf("max CalcGroupVolume=%v want 100", got)
	}

	// Fractional precision: quiet speaker at 0.4 keeps scaling up instead of rounding to 0.
	scaled := ScaleGroupVolumes([]float64{0.4, 39.6}, 0.5, 100) // groupVol = 20, target = 50 -> ratio = 2.5
	if math.Abs(scaled[0]-1.0) > 1e-9 || math.Abs(scaled[1]-99.0) > 1e-9 {
		t.Fatalf("unexpected scaled volumes: %v", scaled)
	}

	// Clamping to maxVolume.
	clamped := ScaleGroupVolumes([]float64{80, 20}, 1.0, 60)
	if clamped[0] > 60 || clamped[1] > 60 {
		t.Fatalf("expected volumes clamped to maxVolume=60, got %v", clamped)
	}

	// Zero group volume assigns target directly.
	fromZero := ScaleGroupVolumes([]float64{0, 0}, 0.25, 100)
	if fromZero[0] != 25 || fromZero[1] != 25 {
		t.Fatalf("expected 25,25 from zero group volume, got %v", fromZero)
	}
}
