// Package luxplugin is lux as a Conduit plugin: `lux conduit manifest|call
// <tool>|view <name>`. It reads the inverter on the gateway's timer, keeps
// the last reading and two days of samples, and draws an energy page from
// them, so a tile never opens its own connection to the dongle. Version 1
// only reads unless the owner sets LUX_PLUGIN_WRITES=1, which adds two
// tools of the owner's own (see writes.go).
package luxplugin

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/datadir"
	"github.com/jefflaplante/aegis-plugin-sdk/lock"
	"github.com/jefflaplante/aegis-plugin-sdk/pathsreport"
	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/aegis-plugin-sdk/protocol"
	"github.com/jefflaplante/aegis-plugin-sdk/schema"
	"github.com/jefflaplante/lux/internal/energy"
	"github.com/jefflaplante/lux/internal/lux"
)

// Dirs is where the plugin keeps its readings: one home, ~/.local/share/lux
// or $LUX_DIR, shared with the command line when both run as one user.
var Dirs = datadir.Spec{Tool: "lux"}

// fresh is how old a kept reading may be before a status call reads the
// inverter itself.
const fresh = 2 * time.Minute

// stale is when the tiles say the reading is old.
const stale = 5 * time.Minute

// maxRegisters bounds one read tool call.
const maxRegisters = 40

// anyPerson is everyone but the timer: the agent, the owner's taps and
// devices, and the command line.
var anyPerson = []string{protocol.OriginAgent, protocol.OriginTap, protocol.OriginCLI, protocol.OriginDevice}

// Reader reads the inverter. The real one is an energy.Dongle; a test
// gives the fake dongle's address.
type Reader interface {
	Read(now time.Time) (energy.Snapshot, error)
	ReadRegisters(input, holding [][2]uint16) (in, hold map[uint16]uint16, err error)
	// Plan and Write are for the owner's write tools; see WritesEnv.
	Plan(start, count uint16) (map[uint16]uint16, error)
	Write(changes []energy.Change) error
}

// New describes the plugin. dir is the --dir flag ("" for none), now the
// clock and r the inverter.
func New(version, dir string, now func() time.Time, r Reader) *plugin.Plugin {
	dir, _ = Dirs.Resolve(dir)
	p := &pl{dir: dir, now: now, r: r}
	lp := &plugin.Plugin{
		Name:    "lux",
		Version: version,
		Description: "The home's solar, battery and grid, read from the EG4 inverter: " +
			"what it is doing now, today's energy and the charge and discharge schedules.",
		Guide: "lux_status answers what the solar, battery and grid are doing now and today's kWh. " +
			"lux_schedules lists the inverter's AC charge, charge priority and forced discharge windows and which one is in charge now. " +
			"lux_read reads raw inverter registers by number (i33 input, h21 holding) or by name. " +
			"These tools only read: they cannot change the inverter.",
		Paths: func() *pathsreport.Report {
			r := Dirs.Report(dir, version, stateFile)
			r.Add("readings", filepath.Join(dir, stateFile), "in the data directory")
			return r
		},
		Tools: []plugin.Tool{
			{
				Name: "sample", Description: "The timer's run: read the inverter and keep the reading for the tiles.",
				Effect: plugin.Write, Origins: plugin.TimerOnly, Changes: []string{"now", "today", "schedules"},
				Run: p.sample,
			},
			{
				Name: "status", Effect: plugin.Read, Origins: anyPerson,
				Description: "What the solar, battery and grid are doing now, and today's energy. " +
					"Answers from the last minute's reading; fresh=true reads the inverter itself.",
				Input: schema.Object(map[string]any{
					"fresh": schema.Boolean("Read the inverter now instead of answering from the last reading."),
				}),
				Run: p.status,
			},
			{
				Name: "schedules", Effect: plugin.Read, Origins: anyPerson,
				Description: "The inverter's AC charge, charge priority and forced discharge schedules: " +
					"each one's windows, power and SOC limit, whether it is on, and which is in charge now.",
				Input: schema.Object(map[string]any{
					"fresh": schema.Boolean("Read the inverter now instead of answering from the last reading."),
				}),
				Run: p.schedules,
			},
			{
				Name: "read", Effect: plugin.Read, Origins: anyPerson, Arg: "registers",
				Description: "Read inverter registers now, by number or name: i33 is input register 33, h21 holding 21, " +
					"i28-i30 a range; a name such as \"Battery Charge Today\" finds the register. At most 40 at once.",
				Input: schema.Object(map[string]any{
					"registers": schema.Strings("The registers to read, each i<n>, h<n>, a range i<n>-i<m>, or a name."),
				}, "registers"),
				Run: p.read,
			},
		},
		Views: []plugin.View{
			{Name: "now", Title: "Energy now", Description: "Battery, solar and grid at the last reading.", Span: 2, Draw: p.drawNow},
			{Name: "today", Title: "Today", Description: "Today's energy, and solar and battery through the day.", Span: 2, Draw: p.drawToday},
			{Name: "schedules", Title: "Schedules", Description: "Charge and discharge windows, and the one in charge now.", Draw: p.drawSchedules},
		},
	}
	if writesOn() {
		lp.Tools = append(lp.Tools, p.writeTools()...)
	}
	return lp
}

type pl struct {
	dir string
	now func() time.Time
	r   Reader
}

// live reads the inverter, one reader at a time, and keeps what it read.
func (p *pl) live() (*energy.Snapshot, error) {
	unlock, err := p.dongle()
	if err != nil {
		return nil, err
	}
	snap, readErr := p.r.Read(p.now())
	unlock()
	if err := record(p.dir, &snap, readErr, p.now()); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	return &snap, nil
}

// dongle takes the lock that keeps two lux plugin calls from talking to
// the dongle at once. (lux publish keeps its own connection open; the
// dongle serves both.)
func (p *pl) dongle() (func(), error) {
	if err := mkdir(p.dir); err != nil {
		return nil, err
	}
	unlock, err := lock.Acquire(filepath.Join(p.dir, "dongle.lock"), 0)
	if errors.Is(err, lock.ErrBusy) {
		return nil, plugin.Refuse("lux is busy: another call is still reading the inverter. Try again.")
	}
	return unlock, err
}

func (p *pl) sample(c *plugin.Call) (*plugin.Result, error) {
	if err := c.Decode(&struct{}{}); err != nil {
		return nil, err
	}
	snap, err := p.live()
	var refusal *plugin.Refusal
	if errors.As(err, &refusal) {
		return nil, err
	}
	if err != nil {
		// Kept as the last error: the tiles say the reading is old and why.
		return plugin.Failf("could not read the inverter: %v", err), nil
	}
	return plugin.OK(fmt.Sprintf("Read: battery %d%%, solar %s, grid %s.",
		snap.Battery.SOC, watts(snap.PVWatts), signedGrid(snap.Grid.Watts())), nil), nil
}

// current answers the kept reading when it is fresh enough, else reads
// the inverter. A failed read falls back to the kept reading with a note.
func (p *pl) current(force bool) (*energy.Snapshot, string, error) {
	s, err := load(p.dir)
	if err != nil {
		return nil, "", err
	}
	if !force && s.Latest != nil && p.now().Sub(s.Latest.At) < fresh {
		return s.Latest, "", nil
	}
	snap, err := p.live()
	if err == nil {
		return snap, "", nil
	}
	var refusal *plugin.Refusal
	if s.Latest == nil || errors.As(err, &refusal) {
		return nil, "", err
	}
	return s.Latest, fmt.Sprintf("The inverter did not answer just now (%v); this is the reading from %s.",
		err, p.ago(s.Latest.At)), nil
}

func (p *pl) status(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Fresh bool `json:"fresh"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	snap, note, err := p.current(in.Fresh)
	if err != nil {
		return failure(err)
	}
	lines := []string{p.statusText(snap)}
	if note != "" {
		lines = append([]string{note}, lines...)
	}
	return plugin.OK(strings.Join(lines, "\n"), map[string]any{
		"reading": snap, "age_seconds": int(p.now().Sub(snap.At).Seconds()),
	}), nil
}

func (p *pl) statusText(s *energy.Snapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Read at %s (%s). Inverter status: %s.\n", s.At.In(p.now().Location()).Format("15:04"), p.ago(s.At), s.Status)
	var strs []string
	for _, st := range s.PV {
		strs = append(strs, fmt.Sprintf("%s %s", st.Name, watts(st.Watts)))
	}
	fmt.Fprintf(&b, "Solar: %s now (%s), %.1f kWh today.\n", watts(s.PVWatts), strings.Join(strs, ", "), s.PVTodayKWh)
	fmt.Fprintf(&b, "Battery: %d%% (health %d%%), %s; %.1f kWh charged and %.1f kWh discharged today.\n",
		s.Battery.SOC, s.Battery.SOH, batteryFlow(s.Battery.Watts()), s.Battery.ChargedKWh, s.Battery.DischargedKWh)
	fmt.Fprintf(&b, "Grid: %s; %.1f kWh imported and %.1f kWh exported today.\n",
		signedGrid(s.Grid.Watts()), s.Grid.ImportKWh, s.Grid.ExportKWh)
	fmt.Fprintf(&b, "Inverter: %s output, %.1f kWh today. Temperatures %d, %d and %d °C.\n",
		watts(s.Inverter.Watts), s.Inverter.TodayKWh, s.Temps.Internal, s.Temps.Radiator1, s.Temps.Radiator2)
	if s.Schedules != nil {
		b.WriteString("In charge now: " + p.activeText(s) + ".")
	}
	return strings.TrimSpace(b.String())
}

func (p *pl) activeText(s *energy.Snapshot) string {
	a := s.Active(p.now())
	if a == nil {
		return "self consumption (no schedule window is open)"
	}
	return fmt.Sprintf("%s (%s)", a.Name, windowsText(a.Windows))
}

func (p *pl) schedules(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Fresh bool `json:"fresh"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	snap, note, err := p.current(in.Fresh)
	if err != nil {
		return failure(err)
	}
	if snap.Schedules == nil {
		return plugin.Failf("the inverter has not sent its schedules yet: try again with fresh=true"), nil
	}
	var lines []string
	if note != "" {
		lines = append(lines, note)
	}
	for _, sc := range snap.Schedules {
		state := "off"
		if sc.Enabled {
			state = "on"
		}
		w := "no windows set"
		if len(sc.Windows) > 0 {
			w = windowsText(sc.Windows)
		}
		lines = append(lines, fmt.Sprintf("%s (%s): %s; power %s, SOC limit %d%%.", sc.Name, state, w, sc.PowerText(), sc.SOCPct))
	}
	lines = append(lines, "In charge now: "+p.activeText(snap)+".")
	return plugin.OK(strings.Join(lines, "\n"), map[string]any{
		"schedules": snap.Schedules, "active": activeKind(snap.Active(p.now())), "read_at": snap.At,
	}), nil
}

// regRef is one register a read call names.
type regRef struct {
	holding bool
	num     uint16
}

func (p *pl) read(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Registers []string `json:"registers"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	var refs []regRef
	seen := map[regRef]bool{}
	for _, arg := range in.Registers {
		got, err := parseRegister(arg)
		if err != nil {
			return plugin.Failf("%v", err), nil
		}
		for _, r := range got {
			if !seen[r] {
				seen[r] = true
				refs = append(refs, r)
			}
		}
	}
	if len(refs) == 0 {
		return plugin.Failf("name at least one register, such as i33 or h21"), nil
	}
	if len(refs) > maxRegisters {
		return plugin.Failf("%d registers is too many: at most %d at once", len(refs), maxRegisters), nil
	}
	var inputs, holds []uint16
	for _, r := range refs {
		if r.holding {
			holds = append(holds, r.num)
		} else {
			inputs = append(inputs, r.num)
		}
	}
	unlock, err := p.dongle()
	if err != nil {
		return nil, err
	}
	inVals, holdVals, readErr := p.r.ReadRegisters(ranges(inputs), ranges(holds))
	unlock()
	var lines []string
	values := []map[string]any{}
	for _, r := range refs {
		kind, prefix, vals := "input", "i", inVals
		if r.holding {
			kind, prefix, vals = "holding", "h", holdVals
		}
		raw, ok := vals[r.num]
		if !ok {
			lines = append(lines, fmt.Sprintf("%s%d: no answer", prefix, r.num))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s%d %s", prefix, r.num, lux.FormatRegister(kind, r.num, raw)))
		values = append(values, map[string]any{"register": fmt.Sprintf("%s%d", prefix, r.num), "type": kind,
			"number": r.num, "name": lux.RegisterName(kind, r.num), "raw": raw})
	}
	if len(values) == 0 && readErr != nil {
		return failure(readErr)
	}
	return plugin.OK(strings.Join(lines, "\n"), map[string]any{"registers": values}), nil
}

// parseRegister reads i<n>, h<n>, i<n>-i<m> (or i<n>-<m>) or a register's
// name.
func parseRegister(arg string) ([]regRef, error) {
	s := strings.ToLower(strings.TrimSpace(arg))
	if s == "" {
		return nil, fmt.Errorf("an empty register")
	}
	if (s[0] == 'i' || s[0] == 'h') && len(s) > 1 && s[1] >= '0' && s[1] <= '9' {
		holding := s[0] == 'h'
		lo, hi, isRange := strings.Cut(s[1:], "-")
		a, err := strconv.ParseUint(lo, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("%q is not a register: try i33 or h21", arg)
		}
		b := a
		if isRange {
			hi = strings.TrimPrefix(hi, s[:1])
			if b, err = strconv.ParseUint(hi, 10, 16); err != nil || b < a {
				return nil, fmt.Errorf("%q is not a range: try i28-i30", arg)
			}
		}
		if b-a >= maxRegisters {
			return nil, fmt.Errorf("%q is more than %d registers", arg, maxRegisters)
		}
		var out []regRef
		for n := a; n <= b; n++ {
			out = append(out, regRef{holding, uint16(n)})
		}
		return out, nil
	}
	matches := lux.FindRegisterByName(s)
	switch {
	case len(matches) == 0:
		return nil, fmt.Errorf("no register is named like %q: use i<n> or h<n>", arg)
	case len(matches) > 1:
		var names []string
		for _, m := range matches {
			names = append(names, fmt.Sprintf("%s%d %s", m.Type[:1], m.Number, m.Def.Name))
		}
		sort.Strings(names)
		if len(names) > 8 {
			names = append(names[:8], "…")
		}
		return nil, fmt.Errorf("%q matches several registers: %s", arg, strings.Join(names, "; "))
	}
	return []regRef{{matches[0].Type == "holding", matches[0].Number}}, nil
}

// ranges groups register numbers into [start, count] reads of at most 40.
func ranges(nums []uint16) [][2]uint16 {
	if len(nums) == 0 {
		return nil
	}
	s := append([]uint16(nil), nums...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	var out [][2]uint16
	start, end := s[0], s[0]
	for _, n := range s[1:] {
		if n-start < maxRegisters {
			end = n
			continue
		}
		out = append(out, [2]uint16{start, end - start + 1})
		start, end = n, n
	}
	return append(out, [2]uint16{start, end - start + 1})
}

// failure turns an error into a tool failure the caller can act on.
func failure(err error) (*plugin.Result, error) {
	var refusal *plugin.Refusal
	if errors.As(err, &refusal) {
		return nil, err
	}
	return plugin.Failf("could not read the inverter: %v", err), nil
}

func (p *pl) ago(t time.Time) string {
	d := p.now().Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.In(p.now().Location()).Format("Jan 2")
}

func watts(w int) string {
	if w < 0 {
		w = -w
	}
	if w >= 1000 {
		return strconv.FormatFloat(math.Round(float64(w)/100)/10, 'f', 1, 64) + " kW"
	}
	return fmt.Sprintf("%d W", w)
}

func batteryFlow(w int) string {
	switch {
	case w > 0:
		return "charging at " + watts(w)
	case w < 0:
		return "discharging at " + watts(w)
	}
	return "idle"
}

func signedGrid(w int) string {
	switch {
	case w > 0:
		return "importing " + watts(w)
	case w < 0:
		return "exporting " + watts(w)
	}
	return "no flow"
}

func windowsText(ws []energy.Window) string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Start+"–"+w.End)
	}
	return strings.Join(out, ", ")
}

func activeKind(a *energy.Schedule) string {
	if a == nil {
		return "self-consumption"
	}
	return a.Kind
}
