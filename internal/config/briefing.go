package config

import (
	"fmt"
	"strconv"
	"strings"
)

// DefaultBriefingTime is the local time of the daily owner briefing.
const DefaultBriefingTime = "08:00"

type briefingFile struct {
	Enabled bool   `yaml:"enabled"`
	Time    string `yaml:"time"`
}

// Briefing is the validated opt-in daily owner briefing of one agent. The zero
// value is disabled (fail closed). Time is HH:MM in the agent time zone.
type Briefing struct {
	Enabled bool
	Time    string
}

// Clock returns the hour and minute of the briefing time.
func (b Briefing) Clock() (hour, minute int, err error) {
	return parseClock(b.Time)
}

// Validate checks that an enabled briefing has a valid time. A disabled
// zero-value policy is always valid.
func (b Briefing) Validate() error {
	if !b.Enabled {
		return nil
	}
	if _, _, err := parseClock(b.Time); err != nil {
		return fmt.Errorf("time: %w", err)
	}
	return nil
}

func parseClock(s string) (int, int, error) {
	h, m, ok := strings.Cut(s, ":")
	if !ok || len(h) != 2 || len(m) != 2 {
		return 0, 0, fmt.Errorf("%q must be HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, fmt.Errorf("%q must be a valid HH:MM time", s)
	}
	return hh, mm, nil
}

func buildBriefing(f *briefingFile) (Briefing, error) {
	if f == nil {
		return Briefing{}, nil
	}
	t := DefaultBriefingTime
	if f.Time != "" {
		t = f.Time
	}
	b := Briefing{Enabled: f.Enabled, Time: t}
	if _, _, err := parseClock(t); err != nil {
		return Briefing{}, fmt.Errorf("time: %w", err)
	}
	return b, nil
}
