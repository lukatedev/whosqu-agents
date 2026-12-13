package config

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalidHours means a business hours value cannot be interpreted.
var ErrInvalidHours = errors.New("config: invalid business hours")

func (w WeekHours) days() [7]DayHours {
	// Index follows time.Weekday: Sunday is 0.
	return [7]DayHours{w.Sunday, w.Monday, w.Tuesday, w.Wednesday, w.Thursday, w.Friday, w.Saturday}
}

// span is one opening interval on a given local date; end may fall on the next date.
type span struct{ start, end time.Time }

func clockOn(date time.Time, loc *time.Location, hhmm string) (time.Time, error) {
	t, err := time.Parse("15:04", hhmm)
	if err != nil || len(hhmm) != 5 {
		return time.Time{}, fmt.Errorf("%w: %q", ErrInvalidHours, hhmm)
	}
	return time.Date(date.Year(), date.Month(), date.Day(), t.Hour(), t.Minute(), 0, 0, loc), nil
}

// spanOn returns the opening interval that starts on the local calendar date of
// day, or ok=false when that weekday is closed. A day that is open but has no
// open/close times is open for the whole day. Close at or before open means the
// interval ends the next day (overnight).
func (w WeekHours) spanOn(day time.Time, loc *time.Location) (span, bool, error) {
	d := w.days()[day.Weekday()]
	if d.Closed {
		return span{}, false, nil
	}
	if d.Open == "" && d.Close == "" {
		start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
		return span{start, start.AddDate(0, 0, 1)}, true, nil
	}
	start, err := clockOn(day, loc, d.Open)
	if err != nil {
		return span{}, false, err
	}
	end, err := clockOn(day, loc, d.Close)
	if err != nil {
		return span{}, false, err
	}
	if end.Equal(start) {
		return span{}, false, fmt.Errorf("%w: open equals close", ErrInvalidHours)
	}
	if end.Before(start) {
		end = end.AddDate(0, 0, 1)
	}
	return span{start, end}, true, nil
}

// IsOpen reports whether a business with the given weekly hours is open at now
// in loc. When it is closed, reopen is the next opening instant. Hours that were
// never set (every day open without times, or every day closed) mean always open.
// Invalid hours return open=true with a non-nil error so the caller can log once
// and keep answering. A nil loc means UTC.
func IsOpen(hours WeekHours, loc *time.Location, now time.Time) (open bool, reopen time.Time, err error) {
	if loc == nil {
		loc = time.UTC
	}
	days := hours.days()
	allClosed := true
	for _, d := range days {
		if !d.Closed {
			allClosed = false
		}
	}
	if allClosed {
		return true, time.Time{}, nil
	}
	local := now.In(loc)
	// Yesterday's overnight interval can still be running.
	for off := -1; off <= 0; off++ {
		sp, ok, err := hours.spanOn(local.AddDate(0, 0, off), loc)
		if err != nil {
			return true, time.Time{}, err
		}
		if ok && !local.Before(sp.start) && local.Before(sp.end) {
			return true, time.Time{}, nil
		}
	}
	for off := 0; off <= 7; off++ {
		sp, ok, err := hours.spanOn(local.AddDate(0, 0, off), loc)
		if err != nil {
			return true, time.Time{}, err
		}
		if ok && sp.start.After(local) {
			return false, sp.start, nil
		}
	}
	// Unreachable once at least one day is open; stay available.
	return true, time.Time{}, nil
}
