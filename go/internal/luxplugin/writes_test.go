package luxplugin

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/protocol"
	"github.com/jefflaplante/lux/internal/energy"
)

func TestNoWriteToolsWithoutTheVariable(t *testing.T) {
	t.Setenv(WritesEnv, "")
	w := newWorld(t)
	m := w.p.Manifest()
	for _, tool := range m.Tools {
		if strings.HasPrefix(tool.Name, "set_") {
			t.Errorf("tool %s offered without %s", tool.Name, WritesEnv)
		}
	}
	all := m.Description + w.p.Guide
	for _, tool := range m.Tools {
		all += tool.Description
	}
	if strings.Contains(all, WritesEnv) || strings.Contains(strings.ToLower(all), "flag") {
		t.Errorf("the manifest tells the agent about the switch: %s", all)
	}
}

func TestOwnerWrites(t *testing.T) {
	t.Setenv(WritesEnv, "1")
	w := newWorld(t)
	if err := w.p.Validate(); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"kind": "forced-discharge", "on": true}
	if res := w.call(protocol.OriginAgent, "set_mode", args); res.OK {
		t.Fatalf("the agent switched a mode: %+v", res)
	}
	res := w.call(protocol.OriginTap, "set_mode", args)
	if !res.OK || !strings.Contains(res.Content, "verified") {
		t.Fatalf("set_mode = %+v", res)
	}
	if got := w.dongle.Holding(21); got != 1<<10|1<<7|1<<4|1<<5 {
		t.Fatalf("h21 = %016b, want forced discharge on and the rest as it was", got)
	}
	again := w.call(protocol.OriginTap, "set_mode", args)
	if !again.OK || !strings.Contains(again.Content, "already on") {
		t.Fatalf("set_mode again = %+v", again)
	}

	res = w.call(protocol.OriginCLI, "set_schedule", map[string]any{
		"kind": "ac-charge", "period": 2, "start": "01:00", "end": "03:30", "soc": 80})
	if !res.OK {
		t.Fatalf("set_schedule = %+v", res)
	}
	if w.dongle.Holding(70) != 1 || w.dongle.Holding(71) != 30<<8|3 || w.dongle.Holding(67) != 80 || w.dongle.Holding(66) != 100 {
		t.Fatalf("ac charge registers = %d %d %d %d", w.dongle.Holding(66), w.dongle.Holding(67), w.dongle.Holding(70), w.dongle.Holding(71))
	}
	// The tiles show the write: the plugin read the inverter after it.
	sc := w.call(protocol.OriginAgent, "schedules", nil)
	if !strings.Contains(sc.Content, "23:00–06:00, 01:00–03:30") || !strings.Contains(sc.Content, "Forced discharge (on)") {
		t.Errorf("schedules after the writes:\n%s", sc.Content)
	}

	log, err := readLog(filepath.Join(w.dir, writeLog))
	if err != nil || len(log) != 2 || log[0].Origin != "tap" || log[1].Tool != "set_schedule" || !log[1].OK {
		t.Fatalf("write log = %+v, %v", log, err)
	}

	for _, bad := range []map[string]any{
		{"kind": "antiisland", "on": false},
		{"kind": "ac-charge"},
	} {
		if r := w.call(protocol.OriginTap, "set_mode", bad); r.OK {
			t.Errorf("set_mode %v = %+v", bad, r)
		}
	}
	for _, bad := range []map[string]any{
		{"kind": "ac-charge", "period": 4, "start": "01:00", "end": "02:00"},
		{"kind": "ac-charge", "period": 1, "start": "25:00", "end": "02:00"},
		{"kind": "ac-charge", "period": 1, "start": "01:00", "end": "02:00", "power": 150},
		{"kind": "forced-discharge", "period": 1, "start": "01:00", "end": "02:00", "power": 20000},
	} {
		if r := w.call(protocol.OriginTap, "set_schedule", bad); r.OK {
			t.Errorf("set_schedule %v = %+v", bad, r)
		}
	}
}

func TestWritesAreRateLimitedAcrossCalls(t *testing.T) {
	t.Setenv(WritesEnv, "1")
	w := newWorld(t)
	for i := 0; i < perMinute; i++ {
		if err := appendLog(filepath.Join(w.dir, writeLog), logEntry{At: w.clock.Add(-time.Duration(i) * time.Second), Tool: "set_mode", OK: true}); err != nil {
			t.Fatal(err)
		}
	}
	if res := w.call(protocol.OriginTap, "set_mode", map[string]any{"kind": "forced-discharge", "on": true}); res.OK || !strings.Contains(res.Error, "too many writes") {
		t.Fatalf("eleventh write in a minute: %+v", res)
	}
	if len(w.dongle.Writes()) != 0 {
		t.Fatalf("the dongle took %v", w.dongle.Writes())
	}
	w.clock = w.clock.Add(2 * time.Minute)
	if res := w.call(protocol.OriginTap, "set_mode", map[string]any{"kind": "forced-discharge", "on": true}); !res.OK {
		t.Fatalf("a write after the minute = %+v", res)
	}
}

func TestWriteRefusesToClearProtection(t *testing.T) {
	d := newWorld(t).dongle
	inv := energy.Dongle{Host: d.Host(), Port: d.Port(), Wait: time.Second}
	h21 := d.Holding(21)
	err := inv.Write([]energy.Change{{Reg: 21, From: h21, To: h21 &^ (1 << 4)}})
	if err == nil || !strings.Contains(err.Error(), "AntiIsland") {
		t.Fatalf("clearing AntiIsland: %v", err)
	}
	err = inv.Write([]energy.Change{{Reg: 21, From: h21 + 1, To: h21 | 1<<10}})
	if err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("a stale From: %v", err)
	}
	if len(d.Writes()) != 0 {
		t.Fatalf("the dongle took %v", d.Writes())
	}
}
