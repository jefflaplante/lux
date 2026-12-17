package energy

import (
	"fmt"
	"time"

	"github.com/jefflaplante/lux/internal/lux"
)

// Change is one holding register to set: To, when it still holds From.
type Change struct {
	Reg, From, To uint16
}

// Plan reads the holding registers a change needs, start to start+count-1,
// so a caller can work out the changes from what the inverter holds now.
func (d Dongle) Plan(start, count uint16) (map[uint16]uint16, error) {
	c, err := d.connect()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.ReadHoldingRange(start, count, d.wait())
}

// Write makes changes on one connection, the way the command line's
// set-mode and set-schedule do: it reads the registers again and writes
// nothing if any no longer holds its From; it writes one at a time, paced
// for the dongle, through lux's allowlist; then it reads them back and
// fails unless each holds its To. Register 21's bits that guard the grid
// are refused here as well as by the caller.
func (d Dongle) Write(changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	lo, hi := changes[0].Reg, changes[0].Reg
	for _, ch := range changes {
		if err := lux.ValidateWrite(ch.Reg, ch.To); err != nil {
			return err
		}
		if ch.Reg == 21 {
			if cleared := lux.ClearedProtectionBits(ch.From, ch.To); len(cleared) > 0 {
				return fmt.Errorf("refusing to turn off %v", cleared)
			}
		}
		lo, hi = min(lo, ch.Reg), max(hi, ch.Reg)
	}
	if hi-lo >= 69 {
		return fmt.Errorf("registers %d-%d are too far apart for one write", lo, hi)
	}
	c, err := d.connect()
	if err != nil {
		return err
	}
	defer c.Close()

	now, err := c.ReadHoldingRange(lo, hi-lo+1, d.wait())
	if err != nil {
		return fmt.Errorf("read h%d-h%d before writing: %w (nothing written)", lo, hi, err)
	}
	for _, ch := range changes {
		if now[ch.Reg] != ch.From {
			return fmt.Errorf("h%d changed since it was read (was %d, now %d); nothing written", ch.Reg, ch.From, now[ch.Reg])
		}
	}
	for i, ch := range changes {
		if i > 0 {
			time.Sleep(pace)
		}
		if err := c.WriteSingle(ch.Reg, ch.To); err != nil {
			return fmt.Errorf("write h%d: %w (%d of %d written)", ch.Reg, err, i, len(changes))
		}
	}
	time.Sleep(pace)
	got, err := c.ReadHoldingRange(lo, hi-lo+1, d.wait())
	if err != nil {
		return fmt.Errorf("written, but the read-back failed: %w", err)
	}
	for _, ch := range changes {
		if got[ch.Reg] != ch.To {
			return fmt.Errorf("written, but h%d reads back %d, not %d", ch.Reg, got[ch.Reg], ch.To)
		}
	}
	return nil
}

// pace is the gap between writes: the dongle drops requests sent back to
// back.
var pace = 500 * time.Millisecond

func (d Dongle) connect() (*lux.Client, error) {
	if d.Host == "" {
		return nil, fmt.Errorf("no dongle address: set LUX_HOST")
	}
	port := d.Port
	if port == 0 {
		port = 8000
	}
	c := lux.NewClient(d.Host, port, datalog, serial)
	if err := c.Connect(); err != nil {
		return nil, err
	}
	return c, nil
}

func (d Dongle) wait() time.Duration {
	if d.Wait <= 0 {
		return 8 * time.Second
	}
	return d.Wait
}

// ScheduleRegisters are a schedule kind's registers: power, SOC limit and
// the three periods' start and end.
func ScheduleRegisters(kind string) (power, soc uint16, periods [3][2]uint16, bit int, ok bool) {
	for _, k := range kinds {
		if k.kind == kind {
			return k.powerReg, k.socReg, k.periods, k.bit, true
		}
	}
	return 0, 0, periods, 0, false
}

// ScheduleKinds are the kinds, in the inverter's order of rank.
func ScheduleKinds() []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = k.kind
	}
	return out
}

// PowerUnit is a kind's unit of power: "%" or "W".
func PowerUnit(kind string) string {
	for _, k := range kinds {
		if k.kind == kind {
			return k.unit
		}
	}
	return ""
}

// ClockRaw encodes HH:MM as a schedule register: hour in the low byte,
// minute in the high byte.
func ClockRaw(hhmm string) (uint16, error) {
	var h, m int
	if n, err := fmt.Sscanf(hhmm, "%d:%d", &h, &m); n != 2 || err != nil || len(hhmm) != 5 || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("%q is not a time: use HH:MM, such as 23:00", hhmm)
	}
	return uint16(m<<8 | h), nil
}
