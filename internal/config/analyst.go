package config

import "fmt"

// DefaultAnalystTime is the local time the daily sales report is computed: late
// enough that the report covers the whole local day.
const DefaultAnalystTime = "23:55"

type analystFile struct {
	Enabled bool   `yaml:"enabled"`
	Time    string `yaml:"time"`
}

// Analyst is the validated opt-in background sales analyst of one agent. The
// zero value is disabled (fail closed). Time is HH:MM in the agent time zone.
type Analyst struct {
	Enabled bool
	Time    string
}

// Clock returns the hour and minute of the report time.
func (a Analyst) Clock() (hour, minute int, err error) { return parseClock(a.Time) }

// Validate checks that an enabled analyst has a valid time.
func (a Analyst) Validate() error {
	if !a.Enabled {
		return nil
	}
	if _, _, err := parseClock(a.Time); err != nil {
		return fmt.Errorf("time: %w", err)
	}
	return nil
}

func buildAnalyst(f *analystFile) (Analyst, error) {
	if f == nil {
		return Analyst{}, nil
	}
	t := DefaultAnalystTime
	if f.Time != "" {
		t = f.Time
	}
	if _, _, err := parseClock(t); err != nil {
		return Analyst{}, fmt.Errorf("time: %w", err)
	}
	return Analyst{Enabled: f.Enabled, Time: t}, nil
}
