package luxplugin

import (
	"fmt"
	"math"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/aegis-plugin-sdk/scene"
	"github.com/jefflaplante/lux/internal/energy"
)

// The tiles draw from the kept reading only: drawing never opens a
// connection to the dongle.

// noReading is what a tile says before the first reading.
func (p *pl) noReading(s *state) scene.Node {
	if s.LastError != "" {
		return scene.VStack(6,
			scene.Chip("Cannot reach the inverter", "warn"),
			scene.Note(s.LastError))
	}
	return scene.Note("No reading yet. The gateway's timer reads the inverter once its entry has a tick on lux's sample tool.")
}

// freshness is the tile's header line and, for an old reading, a warning.
func (p *pl) freshness(v *plugin.ViewCall, s *state) scene.Node {
	at := s.Latest.At
	v.Detail = "at " + at.In(p.now().Location()).Format("15:04")
	if p.now().Sub(at) < stale {
		return nil
	}
	note := "Last read " + p.ago(at) + "."
	if s.LastError != "" {
		note += " " + s.LastError
	}
	return scene.VStack(4, scene.Chip("Reading is old", "warn"), scene.Caption(note))
}

func (p *pl) drawNow(v *plugin.ViewCall) (any, error) {
	s, err := load(p.dir)
	if err != nil {
		return nil, err
	}
	if s.Latest == nil {
		return p.noReading(s), nil
	}
	snap := s.Latest
	b := snap.Battery
	tone := "neutral"
	switch {
	case b.SOC <= 20:
		tone = "crit"
	case b.SOC <= 35:
		tone = "warn"
	}
	solar := scene.Symbol(scene.Figure("Solar", watts(snap.PVWatts), "", fmt.Sprintf("%.1f kWh today", snap.PVTodayKWh)), "clear-day", "ok")
	battery := scene.Symbol(scene.Figure("Battery", watts(b.Watts()), "", direction(b.Watts(), "charging", "discharging", "idle")), "bolt", "accent")
	grid := scene.Figure("Grid", watts(snap.Grid.Watts()), "", direction(snap.Grid.Watts(), "importing", "exporting", "no flow"))
	active := "Self consumption"
	if snap.Schedules != nil {
		if a := snap.Active(p.now()); a != nil {
			active = a.Name + " until " + endOf(a, p.now())
		}
	}
	return scene.VStack(10,
		scene.Headline(fmt.Sprintf("%d%%", b.SOC), "Battery, "+batteryFlow(b.Watts())),
		scene.With(scene.Progress(float64(b.SOC)/100), "tone", tone),
		scene.Figures(solar, battery, grid),
		scene.Caption(fmt.Sprintf("%s · inverter %s · %s", active, watts(snap.Inverter.Watts), snap.Status)),
		p.freshness(v, s),
	), nil
}

func direction(w int, plus, minus, zero string) string {
	switch {
	case w > 0:
		return plus
	case w < 0:
		return minus
	}
	return zero
}

// endOf is when the active window that holds now ends.
func endOf(a *energy.Schedule, now time.Time) string {
	m := now.Hour()*60 + now.Minute()
	for _, w := range a.Windows {
		var sh, sm, eh, em int
		fmt.Sscanf(w.Start, "%d:%d", &sh, &sm)
		fmt.Sscanf(w.End, "%d:%d", &eh, &em)
		start, end := sh*60+sm, eh*60+em
		if (start < end && m >= start && m < end) || (start > end && (m >= start || m < end)) {
			return w.End
		}
	}
	return "later"
}

func (p *pl) drawToday(v *plugin.ViewCall) (any, error) {
	s, err := load(p.dir)
	if err != nil {
		return nil, err
	}
	if s.Latest == nil {
		return p.noReading(s), nil
	}
	snap := s.Latest
	loc := p.now().Location()
	figs := scene.Figures(
		scene.Symbol(scene.Figure("Solar", fmt.Sprintf("%.1f", snap.PVTodayKWh), "kWh", ""), "clear-day", "ok"),
		scene.Figure("Battery", fmt.Sprintf("%.1f", snap.Battery.ChargedKWh), "kWh in", fmt.Sprintf("%.1f kWh out", snap.Battery.DischargedKWh)),
		scene.Figure("Grid", fmt.Sprintf("%.1f", snap.Grid.ImportKWh), "kWh in", fmt.Sprintf("%.1f kWh out", snap.Grid.ExportKWh)),
	)
	labels, pv, soc := halfHours(s.Samples, p.now().In(loc))
	kids := []scene.Node{figs}
	if len(labels) >= 2 {
		kids = append(kids,
			scene.Label("Solar, kW"),
			scene.Chart("line", labels, scene.Series{Name: "Solar kW", Values: pv, Tone: "ok"}),
			scene.Label("Battery, %"),
			scene.Chart("line", labels, scene.Series{Name: "Battery %", Values: soc, Tone: "accent"}),
		)
	} else {
		kids = append(kids, scene.Caption("The day's chart starts after an hour of readings."))
	}
	kids = append(kids, p.freshness(v, s))
	if !sameDay(snap.At.In(loc), p.now().In(loc)) {
		kids = append(kids, scene.Caption("The totals are from "+snap.At.In(loc).Format("Jan 2")+", the last day read."))
	}
	return scene.VStack(10, kids...), nil
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// halfHours averages today's samples into half hours: solar in kW, the
// battery's charge in percent. Half hours with no sample are left out.
func halfHours(samples []Sample, now time.Time) (labels []string, pv, soc []float64) {
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	type acc struct{ pv, soc, n float64 }
	var slots [48]acc
	for _, s := range samples {
		at := s.At.In(now.Location())
		if at.Before(midnight) || at.After(now) {
			continue
		}
		i := int(at.Sub(midnight) / (30 * time.Minute))
		if i < 0 || i >= 48 {
			continue
		}
		slots[i].pv += float64(s.PV)
		slots[i].soc += float64(s.SOC)
		slots[i].n++
	}
	for i, a := range slots {
		if a.n == 0 {
			continue
		}
		labels = append(labels, midnight.Add(time.Duration(i)*30*time.Minute).Format("15:04"))
		pv = append(pv, math.Round(a.pv/a.n/100)/10)
		soc = append(soc, math.Round(a.soc/a.n))
	}
	return labels, pv, soc
}

func (p *pl) drawSchedules(v *plugin.ViewCall) (any, error) {
	s, err := load(p.dir)
	if err != nil {
		return nil, err
	}
	if s.Latest == nil {
		return p.noReading(s), nil
	}
	snap := s.Latest
	if snap.Schedules == nil {
		return scene.Note("The inverter has not sent its schedules yet."), nil
	}
	active := snap.Active(p.now())
	now := "Self consumption"
	if active != nil {
		now = active.Name + " until " + endOf(active, p.now())
	}
	kids := []scene.Node{scene.Metric("Now", now, "", "")}
	for _, sc := range snap.Schedules {
		chip := scene.Chip("off", "muted")
		if sc.Enabled {
			chip = scene.Chip("on", "ok")
		}
		w := "No windows set"
		if len(sc.Windows) > 0 {
			w = windowsText(sc.Windows)
		}
		kids = append(kids,
			scene.Divider(),
			scene.Row(8, scene.Text(sc.Name, "title"), chip),
			scene.Text(w, "mono"),
			scene.Caption(fmt.Sprintf("Power %s · SOC limit %d%%", sc.PowerText(), sc.SOCPct)),
		)
	}
	if f := p.freshness(v, s); f != nil {
		kids = append(kids, f)
	}
	return scene.VStack(6, kids...), nil
}
