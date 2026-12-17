package luxplugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/lock"
	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/lux/internal/energy"
)

const stateFile = "plugin.json"

// keep is how much history the store holds.
const keep = 48 * time.Hour

// Sample is one timer reading, for the day's chart.
type Sample struct {
	At time.Time `json:"at"`
	// PV, Battery (+charge −discharge) and Grid (+import −export) in watts.
	PV      int `json:"pv"`
	Battery int `json:"battery"`
	Grid    int `json:"grid"`
	SOC     int `json:"soc"`
}

type state struct {
	Latest *energy.Snapshot `json:"latest,omitempty"`
	// LastError is the last read that failed, and when; cleared by the
	// next read that works.
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitempty"`
	Samples     []Sample  `json:"samples"`
}

func load(dir string) (*state, error) {
	s := &state{}
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", stateFile, err)
	}
	return s, nil
}

func (s *state) save(dir string) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, stateFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, stateFile))
}

// record keeps a reading that worked, or the error of one that did not.
func record(dir string, snap *energy.Snapshot, readErr error, now time.Time) error {
	if err := mkdir(dir); err != nil {
		return err
	}
	unlock, err := lock.Acquire(filepath.Join(dir, "state.lock"), 0)
	if errors.Is(err, lock.ErrBusy) {
		return plugin.Refuse("lux is busy: another lux is still saving. Try again.")
	}
	if err != nil {
		return err
	}
	defer unlock()
	s, err := load(dir)
	if err != nil {
		return err
	}
	if readErr != nil {
		s.LastError, s.LastErrorAt = readErr.Error(), now
		return s.save(dir)
	}
	if snap.Schedules == nil && s.Latest != nil {
		// The schedules did not arrive this time: keep the last ones.
		snap.Schedules = s.Latest.Schedules
	}
	if s.Latest == nil || !snap.At.Before(s.Latest.At) {
		s.Latest = snap
	}
	s.LastError, s.LastErrorAt = "", time.Time{}
	s.Samples = append(s.Samples, Sample{At: snap.At, PV: snap.PVWatts, Battery: snap.Battery.Watts(),
		Grid: snap.Grid.Watts(), SOC: snap.Battery.SOC})
	cut := now.Add(-keep)
	i := 0
	for i < len(s.Samples) && s.Samples[i].At.Before(cut) {
		i++
	}
	s.Samples = s.Samples[i:]
	return s.save(dir)
}

func mkdir(dir string) error { return os.MkdirAll(dir, 0o700) }
