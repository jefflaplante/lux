package luxplugin

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/lock"
	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/aegis-plugin-sdk/schema"
	"github.com/jefflaplante/lux/internal/energy"
)

// WritesEnv turns on the tools that change the inverter. They are the
// owner's own (a tap or the command line, never the agent), and without
// the variable the plugin does not offer them at all.
const WritesEnv = "LUX_PLUGIN_WRITES"

// writesOn reports whether the owner turned the write tools on.
func writesOn() bool { return os.Getenv(WritesEnv) == "1" }

const writeLog = "writes.jsonl"

// Bounds on writes, kept on disk so they hold across calls (each call is
// a new process).
const (
	perMinute = 10
	perHour   = 30
)

// logEntry is one write attempt in writes.jsonl.
type logEntry struct {
	At      time.Time `json:"at"`
	Origin  string    `json:"origin"`
	Tool    string    `json:"tool"`
	Changes []string  `json:"changes"`
	OK      bool      `json:"ok"`
	Error   string    `json:"error,omitempty"`
}

// guarded runs one write under the write lock, after the rate check, and
// logs it whatever happens.
func (p *pl) guarded(c *plugin.Call, changes []energy.Change, write func() error) error {
	if err := mkdir(p.dir); err != nil {
		return err
	}
	unlock, err := lock.Acquire(filepath.Join(p.dir, "writes.lock"), 0)
	if errors.Is(err, lock.ErrBusy) {
		return plugin.Refuse("lux is busy: another write is still running. Try again.")
	}
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(p.dir, writeLog)
	recent, err := readLog(path)
	if err != nil {
		return err
	}
	now := p.now()
	minute, hour := 0, 0
	for _, e := range recent {
		if now.Sub(e.At) < time.Minute {
			minute++
		}
		if now.Sub(e.At) < time.Hour {
			hour++
		}
	}
	if minute >= perMinute || hour >= perHour {
		return plugin.Refuse("too many writes: at most %d a minute and %d an hour. Try again later.", perMinute, perHour)
	}
	entry := logEntry{At: now, Origin: c.Origin(), Tool: c.Tool.Name}
	for _, ch := range changes {
		entry.Changes = append(entry.Changes, fmt.Sprintf("h%d %d→%d", ch.Reg, ch.From, ch.To))
	}
	werr := write()
	entry.OK = werr == nil
	if werr != nil {
		entry.Error = werr.Error()
	}
	if err := appendLog(path, entry); err != nil {
		return errors.Join(werr, err)
	}
	return werr
}

func readLog(path string) ([]logEntry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []logEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e logEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func appendLog(path string, e logEntry) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(e)
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// writeTools are offered only when WritesEnv is 1.
func (p *pl) writeTools() []plugin.Tool {
	kinds := energy.ScheduleKinds()
	return []plugin.Tool{
		{
			Name: "set_mode", Effect: plugin.Write, Origins: plugin.OwnerOnly, Changes: []string{"now", "schedules"},
			Description: "The owner's own: switch one schedule kind on or off (its bit in register 21).",
			Input: schema.Object(map[string]any{
				"kind": schema.String("The schedule kind.", kinds...),
				"on":   schema.Boolean("true to switch it on, false to switch it off."),
			}, "kind", "on"),
			Run: p.setMode,
		},
		{
			Name: "set_schedule", Effect: plugin.Write, Origins: plugin.OwnerOnly, Changes: []string{"now", "schedules"},
			Description: "The owner's own: set one window of a schedule kind, and optionally its power and SOC limit. " +
				"00:00 to 00:00 clears the window.",
			Input: schema.Object(map[string]any{
				"kind":   schema.String("The schedule kind.", kinds...),
				"period": schema.Integer("The window, 1 to 3."),
				"start":  schema.String("Start, HH:MM."),
				"end":    schema.String("End, HH:MM; before the start runs past midnight."),
				"power":  schema.Integer("Power: a percent for ac-charge, watts for the others. Left out keeps it."),
				"soc":    schema.Integer("SOC limit, percent. Left out keeps it."),
			}, "kind", "period", "start", "end"),
			Run: p.setSchedule,
		},
	}
}

func (p *pl) setMode(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Kind string `json:"kind"`
		On   *bool  `json:"on"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	_, _, _, bit, ok := energy.ScheduleRegisters(in.Kind)
	if !ok || in.On == nil {
		return plugin.Failf("name a kind (%s) and on: true or false", strings.Join(energy.ScheduleKinds(), ", ")), nil
	}
	held, err := p.plan(21, 1)
	if err != nil {
		return failure(err)
	}
	from := held[21]
	to := from &^ (1 << bit)
	if *in.On {
		to = from | 1<<bit
	}
	state := map[bool]string{true: "on", false: "off"}[*in.On]
	if to == from {
		res := plugin.OK(fmt.Sprintf("%s is already %s.", in.Kind, state), nil)
		res.Changed = []string{}
		return res, nil
	}
	changes := []energy.Change{{Reg: 21, From: from, To: to}}
	if err := p.guarded(c, changes, func() error { return p.withDongle(func() error { return p.r.Write(changes) }) }); err != nil {
		return failure(err)
	}
	p.refresh()
	return plugin.OK(fmt.Sprintf("%s is now %s (verified).", in.Kind, state), map[string]any{"register": 21, "from": from, "to": to}), nil
}

func (p *pl) setSchedule(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Kind   string `json:"kind"`
		Period int    `json:"period"`
		Start  string `json:"start"`
		End    string `json:"end"`
		Power  *int   `json:"power"`
		SOC    *int   `json:"soc"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	powerReg, socReg, periods, _, ok := energy.ScheduleRegisters(in.Kind)
	if !ok {
		return plugin.Failf("kind is one of %s", strings.Join(energy.ScheduleKinds(), ", ")), nil
	}
	if in.Period < 1 || in.Period > 3 {
		return plugin.Failf("period is 1, 2 or 3"), nil
	}
	start, err := energy.ClockRaw(in.Start)
	if err != nil {
		return plugin.Failf("start: %v", err), nil
	}
	end, err := energy.ClockRaw(in.End)
	if err != nil {
		return plugin.Failf("end: %v", err), nil
	}
	want := map[uint16]uint16{periods[in.Period-1][0]: start, periods[in.Period-1][1]: end}
	if in.Power != nil {
		limit := 100
		if energy.PowerUnit(in.Kind) == "W" {
			limit = 18000
		}
		if *in.Power < 0 || *in.Power > limit {
			return plugin.Failf("power for %s is 0 to %d %s", in.Kind, limit, energy.PowerUnit(in.Kind)), nil
		}
		want[powerReg] = uint16(*in.Power)
	}
	if in.SOC != nil {
		if *in.SOC < 0 || *in.SOC > 100 {
			return plugin.Failf("soc is 0 to 100"), nil
		}
		want[socReg] = uint16(*in.SOC)
	}
	held, err := p.plan(powerReg, 8)
	if err != nil {
		return failure(err)
	}
	var changes []energy.Change
	for reg := powerReg; reg < powerReg+8; reg++ {
		if to, ok := want[reg]; ok && held[reg] != to {
			changes = append(changes, energy.Change{Reg: reg, From: held[reg], To: to})
		}
	}
	if len(changes) == 0 {
		res := plugin.OK(fmt.Sprintf("%s period %d is already %s–%s.", in.Kind, in.Period, in.Start, in.End), nil)
		res.Changed = []string{}
		return res, nil
	}
	if err := p.guarded(c, changes, func() error { return p.withDongle(func() error { return p.r.Write(changes) }) }); err != nil {
		return failure(err)
	}
	p.refresh()
	what := fmt.Sprintf("%s–%s", in.Start, in.End)
	if start == 0 && end == 0 {
		what = "cleared"
	}
	return plugin.OK(fmt.Sprintf("%s period %d is now %s (verified, %d registers written).", in.Kind, in.Period, what, len(changes)),
		map[string]any{"changes": changes}), nil
}

// plan reads holding registers, one reader at a time.
func (p *pl) plan(start, count uint16) (map[uint16]uint16, error) {
	var held map[uint16]uint16
	err := p.withDongle(func() (err error) {
		held, err = p.r.Plan(start, count)
		return err
	})
	return held, err
}

func (p *pl) withDongle(fn func() error) error {
	unlock, err := p.dongle()
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// refresh reads the inverter after a write so the tiles show it; a
// failure leaves the timer to catch up.
func (p *pl) refresh() {
	_, _ = p.live()
}
