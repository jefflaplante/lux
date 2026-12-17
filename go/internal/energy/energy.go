// Package energy reads the inverter once and says what it is doing in
// plain figures: solar, battery, grid, the day's totals and the charge and
// discharge schedules. The Conduit plugin is built on it; the command
// line's own commands are not.
package energy

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jefflaplante/lux/internal/lux"
)

// The placeholder serials every request carries; the dongle answers for
// its own inverter whatever they say (see cmd/root.go).
const (
	datalog = "AAAAAAAAAA"
	serial  = "1234567890"
)

// Dongle is where the WiFi dongle listens.
type Dongle struct {
	Host string
	Port int
	// Wait bounds one read; zero is 8 seconds.
	Wait time.Duration
}

// Snapshot is the inverter at one moment.
type Snapshot struct {
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	// Modes are the flags of holding register 21 that are on.
	Modes   []string `json:"modes,omitempty"`
	PV      []String `json:"pv"`
	PVWatts int      `json:"pv_watts"`
	// PVTodayKWh is the strings' energy today.
	PVTodayKWh float64  `json:"pv_today_kwh"`
	Battery    Battery  `json:"battery"`
	Grid       Grid     `json:"grid"`
	Inverter   Inverter `json:"inverter"`
	Temps      Temps    `json:"temperature_c"`
	// Schedules are nil when the holding registers did not arrive.
	Schedules []Schedule `json:"schedules,omitempty"`
}

// String is one PV string.
type String struct {
	Name     string  `json:"name"`
	Volts    float64 `json:"volts"`
	Watts    int     `json:"watts"`
	TodayKWh float64 `json:"today_kwh"`
}

// Battery is the battery bank.
type Battery struct {
	SOC            int     `json:"soc_pct"`
	SOH            int     `json:"soh_pct"`
	Volts          float64 `json:"volts"`
	ChargeWatts    int     `json:"charge_watts"`
	DischargeWatts int     `json:"discharge_watts"`
	ChargedKWh     float64 `json:"charged_today_kwh"`
	DischargedKWh  float64 `json:"discharged_today_kwh"`
}

// Watts is the battery's power: positive charging, negative discharging.
func (b Battery) Watts() int { return b.ChargeWatts - b.DischargeWatts }

// Grid is the connection to the utility.
type Grid struct {
	ImportWatts int     `json:"import_watts"`
	ExportWatts int     `json:"export_watts"`
	ImportKWh   float64 `json:"import_today_kwh"`
	ExportKWh   float64 `json:"export_today_kwh"`
}

// Watts is the grid's power: positive importing, negative exporting.
func (g Grid) Watts() int { return g.ImportWatts - g.ExportWatts }

// Inverter is the inverter's own output.
type Inverter struct {
	Watts    int     `json:"watts"`
	TodayKWh float64 `json:"today_kwh"`
}

// Temps are the inverter's temperatures in °C.
type Temps struct {
	Internal  int `json:"internal"`
	Radiator1 int `json:"radiator1"`
	Radiator2 int `json:"radiator2"`
}

// Schedule is one of the three schedule groups.
type Schedule struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Power is a percent for AC charge and raw watts for the other two
	// (h74 and h82 hold watts on this firmware); PowerUnit says which.
	Power     int      `json:"power"`
	PowerUnit string   `json:"power_unit"`
	SOCPct    int      `json:"soc_pct"`
	Windows   []Window `json:"windows"`
}

// Window is one period of a schedule that is set (not 00:00-00:00).
type Window struct {
	Period int    `json:"period"`
	Start  string `json:"start"`
	End    string `json:"end"`
}

// Kinds of schedule, with their registers and their bit in register 21.
// The same layout as the command line's set-schedule.
var kinds = []struct {
	kind, name       string
	bit              int
	unit             string
	powerReg, socReg uint16
	periods          [3][2]uint16
}{
	{"ac-charge", "AC charge", 7, "%", 66, 67, [3][2]uint16{{68, 69}, {70, 71}, {72, 73}}},
	{"charge-priority", "Charge priority", 11, "W", 74, 75, [3][2]uint16{{76, 77}, {78, 79}, {80, 81}}},
	{"forced-discharge", "Forced discharge", 10, "W", 82, 83, [3][2]uint16{{84, 85}, {86, 87}, {88, 89}}},
}

// The registers a snapshot needs.
var (
	inputRanges   = [][2]uint16{{0, 38}, {64, 3}}
	holdingRanges = [][2]uint16{{21, 69}} // 21 and 66-89, in one request
)

// Read connects, reads what a snapshot needs and decodes it.
func (d Dongle) Read(now time.Time) (Snapshot, error) {
	in, hold, err := d.ReadRegisters(inputRanges, holdingRanges)
	s, derr := Decode(in, hold, now)
	if derr != nil {
		if err != nil {
			return Snapshot{}, err
		}
		return Snapshot{}, derr
	}
	// Missing schedules alone still make a snapshot.
	return s, nil
}

// ReadRegisters reads ranges of input and holding registers, each range
// [start, count]. It answers what arrived; the error names what did not.
func (d Dongle) ReadRegisters(input, holding [][2]uint16) (in, hold map[uint16]uint16, err error) {
	if d.Host == "" {
		return nil, nil, errors.New("no dongle address: set LUX_HOST")
	}
	port := d.Port
	if port == 0 {
		port = 8000
	}
	wait := d.Wait
	if wait <= 0 {
		wait = 8 * time.Second
	}
	c := lux.NewClient(d.Host, port, datalog, serial)
	if err := c.Connect(); err != nil {
		return nil, nil, err
	}
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		_ = c.Listen(nil)
	}()
	defer func() {
		c.Close()
		<-listening
	}()

	type req struct {
		holding      bool
		start, count uint16
	}
	var reqs []req
	for _, r := range input {
		reqs = append(reqs, req{false, r[0], r[1]})
	}
	for _, r := range holding {
		reqs = append(reqs, req{true, r[0], r[1]})
	}
	have := func(r req) bool {
		for i := uint16(0); i < r.count; i++ {
			get := c.GetInput
			if r.holding {
				get = c.GetHolding
			}
			if _, ok := get(r.start + i); !ok {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		missing := 0
		for _, r := range reqs {
			if have(r) {
				continue
			}
			missing++
			if r.holding {
				err = c.ReadHold(r.start, r.count)
			} else {
				err = c.ReadInput(r.start, r.count)
			}
			if err != nil {
				return nil, nil, err
			}
			// The dongle drops requests sent back to back.
			if !sleepUntil(deadline, 300*time.Millisecond, func() bool { return have(r) }) {
				break
			}
		}
		if missing == 0 {
			break
		}
	}

	in, hold = map[uint16]uint16{}, map[uint16]uint16{}
	var gone []string
	for _, r := range reqs {
		get, dst, kind := c.GetInput, in, "input"
		if r.holding {
			get, dst, kind = c.GetHolding, hold, "holding"
		}
		ok := true
		for i := uint16(0); i < r.count; i++ {
			if v, got := get(r.start + i); got {
				dst[r.start+i] = v
			} else {
				ok = false
			}
		}
		if !ok {
			gone = append(gone, fmt.Sprintf("%s %d-%d", kind, r.start, r.start+r.count-1))
		}
	}
	if len(gone) > 0 {
		err = fmt.Errorf("the dongle did not answer for %s within %s", strings.Join(gone, ", "), wait)
	}
	return in, hold, err
}

// sleepUntil waits up to step, returning early once done holds; false
// when the deadline passed.
func sleepUntil(deadline time.Time, step time.Duration, done func() bool) bool {
	end := time.Now().Add(step)
	for time.Now().Before(end) {
		if done() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Now().Before(deadline)
}

// Decode turns register values into a snapshot. Input registers 0-37 and
// 64-66 are required; without holding 21 and 66-89 the snapshot has no
// modes and no schedules.
func Decode(in, hold map[uint16]uint16, at time.Time) (Snapshot, error) {
	for _, r := range inputRanges {
		for i := uint16(0); i < r[1]; i++ {
			if _, ok := in[r[0]+i]; !ok {
				return Snapshot{}, fmt.Errorf("input register %d is missing", r[0]+i)
			}
		}
	}
	tenth := func(reg uint16) float64 { return float64(in[reg]) / 10 }
	w := func(reg uint16) int { return int(in[reg]) }
	s := Snapshot{At: at, Status: lux.StatusCodes[in[0]]}
	if s.Status == "" {
		s.Status = fmt.Sprintf("Unknown (%d)", in[0])
	}
	for i, regs := range [][3]uint16{{1, 7, 28}, {2, 8, 29}, {3, 9, 30}} {
		st := String{Name: fmt.Sprintf("PV%d", i+1), Volts: tenth(regs[0]), Watts: w(regs[1]), TodayKWh: tenth(regs[2])}
		s.PV = append(s.PV, st)
		s.PVWatts += st.Watts
		s.PVTodayKWh += st.TodayKWh
	}
	s.PVTodayKWh = round1(s.PVTodayKWh)
	s.Battery = Battery{
		SOC: int(in[5] & 0xFF), SOH: int(in[5] >> 8), Volts: tenth(4),
		ChargeWatts: w(10), DischargeWatts: w(11), ChargedKWh: tenth(33), DischargedKWh: tenth(34),
	}
	s.Grid = Grid{ImportWatts: w(27), ExportWatts: w(26), ImportKWh: tenth(37), ExportKWh: tenth(36)}
	s.Inverter = Inverter{Watts: w(16), TodayKWh: tenth(31)}
	s.Temps = Temps{Internal: int(int16(in[64])), Radiator1: int(int16(in[65])), Radiator2: int(int16(in[66]))}

	flags, ok := hold[21]
	if !ok {
		return s, nil
	}
	bits := make([]int, 0, len(lux.MasterFunctionBits))
	for b := range lux.MasterFunctionBits {
		bits = append(bits, b)
	}
	sort.Ints(bits)
	for _, b := range bits {
		if flags&(1<<b) != 0 {
			s.Modes = append(s.Modes, lux.MasterFunctionBits[b])
		}
	}
	for _, k := range kinds {
		sc := Schedule{Kind: k.kind, Name: k.name, Enabled: flags&(1<<k.bit) != 0,
			Power: int(hold[k.powerReg]), PowerUnit: k.unit, SOCPct: int(hold[k.socReg]), Windows: []Window{}}
		complete := true
		for i, p := range k.periods {
			start, ok1 := hold[p[0]]
			end, ok2 := hold[p[1]]
			if !ok1 || !ok2 {
				complete = false
				continue
			}
			if start == 0 && end == 0 {
				continue
			}
			sc.Windows = append(sc.Windows, Window{Period: i + 1, Start: clock(start), End: clock(end)})
		}
		if complete {
			s.Schedules = append(s.Schedules, sc)
		}
	}
	return s, nil
}

// clock is a schedule register as HH:MM: the hour in the low byte, the
// minute in the high byte.
func clock(raw uint16) string {
	return fmt.Sprintf("%02d:%02d", raw&0xFF, raw>>8)
}

func round1(f float64) float64 {
	return float64(int(f*10+0.5)) / 10
}

// PowerText is the schedule's power as a person reads it.
func (sc Schedule) PowerText() string {
	if sc.PowerUnit == "%" {
		return fmt.Sprintf("%d%%", sc.Power)
	}
	if sc.Power >= 1000 {
		return fmt.Sprintf("%.1f kW", float64(sc.Power)/1000)
	}
	return fmt.Sprintf("%d W", sc.Power)
}

// Active is the schedule in charge at t, by the inverter's order
// (forced discharge over charge priority over AC charge), or "" for self
// consumption. The command line's schedules chart uses the same order.
func (s Snapshot) Active(t time.Time) *Schedule {
	m := t.Hour()*60 + t.Minute()
	var out *Schedule
	for i := range s.Schedules {
		sc := &s.Schedules[i]
		if !sc.Enabled {
			continue
		}
		for _, w := range sc.Windows {
			if within(m, minutes(w.Start), minutes(w.End)) {
				out = sc // later kinds outrank earlier ones
			}
		}
	}
	return out
}

func minutes(hhmm string) int {
	var h, m int
	fmt.Sscanf(hhmm, "%d:%d", &h, &m)
	return h*60 + m
}

// within reports whether minute m is in [start, end), across midnight
// when end is before start.
func within(m, start, end int) bool {
	switch {
	case start < end:
		return m >= start && m < end
	case start > end:
		return m >= start || m < end
	}
	return false
}
