package energy

import (
	"strings"
	"testing"
	"time"

	"github.com/jefflaplante/lux/internal/luxtest"
)

func TestReadFromTheDongle(t *testing.T) {
	d := luxtest.Start(t)
	d.Household()
	at := time.Date(2026, 12, 17, 14, 5, 0, 0, time.Local)
	s, err := Dongle{Host: d.Host(), Port: d.Port(), Wait: 3 * time.Second}.Read(at)
	if err != nil {
		t.Fatal(err)
	}
	if s.PVWatts != 6100 || s.PVTodayKWh != 35.3 {
		t.Errorf("pv = %d W, %.1f kWh; want 6100 W, 35.3 kWh", s.PVWatts, s.PVTodayKWh)
	}
	if b := s.Battery; b.SOC != 84 || b.SOH != 99 || b.Watts() != 2100 || b.ChargedKWh != 14.2 || b.DischargedKWh != 6.1 {
		t.Errorf("battery = %+v", b)
	}
	if g := s.Grid; g.Watts() != -850 || g.ExportKWh != 4.8 || g.ImportKWh != 3.5 {
		t.Errorf("grid = %+v", g)
	}
	if strings.Join(s.Modes, ",") != "AntiIsland,NeutralDetect,ACCharge" {
		t.Errorf("modes = %v", s.Modes)
	}
	if len(s.Schedules) != 3 {
		t.Fatalf("schedules = %+v", s.Schedules)
	}
	ac := s.Schedules[0]
	if !ac.Enabled || ac.Power != 100 || ac.PowerText() != "100%" || ac.SOCPct != 90 || len(ac.Windows) != 1 || ac.Windows[0] != (Window{1, "23:00", "06:00"}) {
		t.Errorf("ac charge = %+v", ac)
	}
	fd := s.Schedules[2]
	if fd.Enabled || fd.Windows[0] != (Window{1, "17:30", "20:00"}) || fd.PowerText() != "4.0 kW" {
		t.Errorf("forced discharge = %+v", fd)
	}
}

func TestReadSaysWhatDidNotArrive(t *testing.T) {
	d := luxtest.Start(t)
	d.Silence()
	_, err := Dongle{Host: d.Host(), Port: d.Port(), Wait: 700 * time.Millisecond}.Read(time.Now())
	if err == nil || !strings.Contains(err.Error(), "input 0-37") {
		t.Fatalf("err = %v, want it to name input 0-37", err)
	}
}

func TestReadWithoutAnAddress(t *testing.T) {
	if _, err := (Dongle{}).Read(time.Now()); err == nil || !strings.Contains(err.Error(), "LUX_HOST") {
		t.Fatalf("err = %v", err)
	}
}

func TestActiveFollowsTheInvertersOrder(t *testing.T) {
	s := Snapshot{Schedules: []Schedule{
		{Kind: "ac-charge", Enabled: true, Windows: []Window{{1, "23:00", "06:00"}}},
		{Kind: "charge-priority", Enabled: true, Windows: []Window{{1, "05:00", "07:00"}}},
		{Kind: "forced-discharge", Enabled: false, Windows: []Window{{1, "05:30", "06:30"}}},
	}}
	day := func(h, m int) time.Time { return time.Date(2026, 12, 17, h, m, 0, 0, time.Local) }
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{day(23, 30), "ac-charge"},
		{day(2, 0), "ac-charge"},
		{day(5, 45), "charge-priority"}, // both; charge priority outranks
		{day(6, 30), "charge-priority"},
		{day(7, 0), ""},
		{day(12, 0), ""},
	} {
		got := ""
		if a := s.Active(c.at); a != nil {
			got = a.Kind
		}
		if got != c.want {
			t.Errorf("Active(%s) = %q, want %q", c.at.Format("15:04"), got, c.want)
		}
	}
}

func TestDecodeNeedsTheInputRegisters(t *testing.T) {
	if _, err := Decode(map[uint16]uint16{0: 1}, nil, time.Now()); err == nil {
		t.Fatal("decoded without registers 1-37")
	}
}
