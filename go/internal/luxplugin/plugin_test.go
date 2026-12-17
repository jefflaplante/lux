package luxplugin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/aegis-plugin-sdk/plugintest"
	"github.com/jefflaplante/aegis-plugin-sdk/protocol"
	"github.com/jefflaplante/lux/internal/energy"
	"github.com/jefflaplante/lux/internal/luxtest"
)

// world is a plugin on a fake dongle with a clock a test moves.
type world struct {
	t      *testing.T
	dongle *luxtest.Dongle
	clock  time.Time
	p      *plugin.Plugin
	dir    string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, dongle: luxtest.Start(t), dir: t.TempDir(),
		clock: time.Date(2026, 12, 17, 14, 5, 0, 0, time.Local)}
	w.dongle.Household()
	d := energy.Dongle{Host: w.dongle.Host(), Port: w.dongle.Port(), Wait: 2 * time.Second}
	w.p = New("test", w.dir, func() time.Time { return w.clock }, d)
	return w
}

func (w *world) call(origin, tool string, args map[string]any) *plugin.Result {
	w.t.Helper()
	raw, _ := json.Marshal(args)
	if args == nil {
		raw = []byte("{}")
	}
	res, err := w.p.Call(tool, raw, protocol.CallContext{Origin: origin})
	if err != nil {
		w.t.Fatalf("%s %s: %v", origin, tool, err)
	}
	return res
}

func TestManifestOnlyReads(t *testing.T) {
	w := newWorld(t)
	if err := w.p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range w.p.Manifest().Tools {
		if tool.Effect == plugin.Write && tool.Name != "sample" {
			t.Errorf("tool %s writes", tool.Name)
		}
		if strings.Contains(strings.ToLower(tool.Description), "flag") {
			t.Errorf("tool %s talks about a flag", tool.Name)
		}
	}
}

func TestTilesBeforeTheFirstReading(t *testing.T) {
	w := newWorld(t)
	plugintest.CheckPlugin(t, w.p)
	res := plugintest.Draw(t, w.p, "now", nil, plugin.AllCapabilities...)
	if !strings.Contains(string(mustJSON(t, res.Root)), "No reading yet") {
		t.Errorf("now before a reading: %s", mustJSON(t, res.Root))
	}
	if w.dongle.Reads() != 0 {
		t.Errorf("drawing read the dongle %d times", w.dongle.Reads())
	}
}

func TestTimerReadsAndTilesDrawFromIt(t *testing.T) {
	w := newWorld(t)
	res := w.call(protocol.OriginTimer, "sample", nil)
	if !res.OK || !strings.Contains(res.Content, "battery 84%") {
		t.Fatalf("sample = %+v", res)
	}
	reads := w.dongle.Reads()
	plugintest.CheckPlugin(t, w.p)
	for _, view := range []string{"now", "today", "schedules"} {
		plugintest.Draw(t, w.p, view, nil, plugin.AllCapabilities...)
	}
	now := mustJSON(t, plugintest.Draw(t, w.p, "now", nil, plugin.AllCapabilities...).Root)
	for _, want := range []string{"84%", "6.1 kW", "Self consumption", "charging"} {
		if !strings.Contains(now, want) {
			t.Errorf("now tile lacks %q: %s", want, now)
		}
	}
	if w.dongle.Reads() != reads {
		t.Errorf("drawing the tiles read the dongle")
	}

	// The agent's status answers from the reading while it is fresh.
	w.clock = w.clock.Add(time.Minute)
	st := w.call(protocol.OriginAgent, "status", nil)
	if !st.OK || !strings.Contains(st.Content, "Battery: 84%") || !strings.Contains(st.Content, "exporting 850 W") {
		t.Fatalf("status = %+v", st)
	}
	if w.dongle.Reads() != reads {
		t.Errorf("a fresh status read the dongle")
	}
	// fresh=true reads it again.
	w.call(protocol.OriginAgent, "status", map[string]any{"fresh": true})
	if w.dongle.Reads() == reads {
		t.Errorf("fresh=true did not read the dongle")
	}
}

func TestOldReadingIsReadAgainOrSaidToBeOld(t *testing.T) {
	w := newWorld(t)
	w.call(protocol.OriginTimer, "sample", nil)
	w.clock = w.clock.Add(10 * time.Minute)
	w.dongle.Silence()
	w.p = New("test", w.dir, func() time.Time { return w.clock },
		energy.Dongle{Host: w.dongle.Host(), Port: w.dongle.Port(), Wait: 500 * time.Millisecond})

	st := w.call(protocol.OriginAgent, "status", nil)
	if !st.OK || !strings.Contains(st.Content, "did not answer just now") || !strings.Contains(st.Content, "10 min ago") {
		t.Fatalf("status from an old reading = %+v", st)
	}
	timer := w.call(protocol.OriginTimer, "sample", nil)
	if timer.OK {
		t.Fatalf("sample with a silent dongle = %+v", timer)
	}
	now := mustJSON(t, plugintest.Draw(t, w.p, "now", nil, plugin.AllCapabilities...).Root)
	if !strings.Contains(now, "Reading is old") || !strings.Contains(now, "did not answer") {
		t.Errorf("now tile with an old reading: %s", now)
	}
}

func TestSchedulesSayWhichIsInCharge(t *testing.T) {
	w := newWorld(t)
	w.clock = time.Date(2026, 12, 17, 23, 30, 0, 0, time.Local)
	res := w.call(protocol.OriginAgent, "schedules", nil)
	if !res.OK {
		t.Fatalf("schedules = %+v", res)
	}
	for _, want := range []string{"AC charge (on): 23:00–06:00; power 100%, SOC limit 90%.",
		"Forced discharge (off): 17:30–20:00", "Charge priority (off): no windows set",
		"In charge now: AC charge (23:00–06:00)."} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("schedules lacks %q:\n%s", want, res.Content)
		}
	}
	tile := mustJSON(t, plugintest.Draw(t, w.p, "schedules", nil, plugin.AllCapabilities...).Root)
	if !strings.Contains(tile, "AC charge until 06:00") {
		t.Errorf("schedules tile: %s", tile)
	}
}

func TestReadRegisters(t *testing.T) {
	w := newWorld(t)
	res := w.call(protocol.OriginAgent, "read", map[string]any{"registers": []string{"i33", "h21", "i28-i30", "Grid Export Today"}})
	if !res.OK {
		t.Fatalf("read = %+v", res)
	}
	for _, want := range []string{"i33 Battery Charge Today: 14.2", "h21 ", "i28 ", "i30 ", "i36 Grid Export Today: 4.8"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("read lacks %q:\n%s", want, res.Content)
		}
	}
	for _, bad := range [][]string{{"x9"}, {"battery"}, {"i0-i99"}, {}} {
		if r := w.call(protocol.OriginAgent, "read", map[string]any{"registers": bad}); r.OK {
			t.Errorf("read %v = %+v, want a failure", bad, r)
		}
	}
}

func TestTheTimerToolIsTheTimers(t *testing.T) {
	w := newWorld(t)
	if res := w.call(protocol.OriginAgent, "sample", nil); res.OK {
		t.Fatalf("the agent ran the timer's tool: %+v", res)
	}
}

func TestHalfHours(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 10, 0, 0, time.Local)
	at := func(h, m int) time.Time { return time.Date(2026, 12, 17, h, m, 0, 0, time.Local) }
	labels, pv, soc := halfHours([]Sample{
		{At: at(8, 59).Add(-24 * time.Hour), PV: 9999, SOC: 1}, // yesterday
		{At: at(8, 0), PV: 1000, SOC: 50},
		{At: at(8, 10), PV: 2000, SOC: 52},
		{At: at(9, 5), PV: 3500, SOC: 60},
	}, now)
	if strings.Join(labels, ",") != "08:00,09:00" || pv[0] != 1.5 || pv[1] != 3.5 || soc[0] != 51 || soc[1] != 60 {
		t.Fatalf("halfHours = %v %v %v", labels, pv, soc)
	}
}

func TestThroughTheGateway(t *testing.T) {
	if testing.Short() {
		t.Skip("builds lux")
	}
	d := luxtest.Start(t)
	d.Household()
	g := &plugintest.Gateway{Path: plugintest.Build(t, "github.com/jefflaplante/lux"), Name: "lux",
		Args: []string{"conduit"},
		Env:  map[string]string{"LUX_HOST": d.Host(), "LUX_PORT": itoa(d.Port()), "LUX_DIR": t.TempDir()}}
	if _, err := g.Manifest(); err != nil {
		t.Fatal(err)
	}
	if res, err := g.Tick("sample"); err != nil || !res.OK {
		t.Fatalf("tick = %+v, %v", res, err)
	}
	res, err := g.Agent("status", nil, true)
	if err != nil || !res.OK || !strings.Contains(res.Content, "Battery: 84%") {
		t.Fatalf("status = %+v, %v", res, err)
	}
	view, err := g.View("now", nil)
	if err != nil || !view.OK {
		t.Fatalf("view now = %+v, %v", view, err)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
