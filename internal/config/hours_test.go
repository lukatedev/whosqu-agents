package config

import (
	"errors"
	"testing"
	"time"
)

func bogota(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Bogota")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	return loc
}

func at(loc *time.Location, s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		panic(err)
	}
	return t
}

func TestBusinessHours_IsOpenOvernightAndClosedDays(t *testing.T) {
	loc := bogota(t)
	closed := DayHours{Closed: true}
	day := DayHours{Open: "09:00", Close: "18:00"}
	night := DayHours{Open: "20:00", Close: "02:00"}
	h := WeekHours{Monday: day, Tuesday: day, Wednesday: day, Thursday: day, Friday: night, Saturday: closed, Sunday: closed}
	// 2026-12-14 is a Monday.
	cases := []struct {
		now    string
		open   bool
		reopen string
	}{
		{"2026-12-14 10:00", true, ""},
		{"2026-12-14 08:59", false, "2026-12-14 09:00"},
		{"2026-12-14 18:00", false, "2026-12-15 09:00"},
		{"2026-12-18 21:00", true, ""},                  // Friday night shift
		{"2026-12-19 01:30", true, ""},                  // still Friday's shift on Saturday
		{"2026-12-19 02:00", false, "2026-12-21 09:00"}, // Saturday and Sunday closed
		{"2026-12-20 12:00", false, "2026-12-21 09:00"},
		{"2026-12-18 19:00", false, "2026-12-18 20:00"},
	}
	for _, c := range cases {
		open, reopen, err := IsOpen(h, loc, at(loc, c.now))
		if err != nil || open != c.open {
			t.Fatalf("%s: open=%v err=%v, want %v", c.now, open, err, c.open)
		}
		if !open && !reopen.Equal(at(loc, c.reopen)) {
			t.Errorf("%s: reopen %v, want %s", c.now, reopen, c.reopen)
		}
	}
	// The same instant is judged in the agent zone, not UTC.
	if open, _, _ := IsOpen(h, loc, at(loc, "2026-12-14 10:00").UTC()); !open {
		t.Error("an instant given in UTC must be converted to the agent zone")
	}
}

func TestBusinessHours_MissingOrInvalidMeansOpen(t *testing.T) {
	loc := bogota(t)
	now := at(loc, "2026-12-14 03:00")
	if open, _, err := IsOpen(WeekHours{}, loc, now); !open || err != nil {
		t.Fatalf("zero hours: open=%v err=%v", open, err)
	}
	allClosed := DefaultBusiness().Hours
	if open, _, err := IsOpen(allClosed, loc, now); !open || err != nil {
		t.Fatalf("unset (all closed) hours: open=%v err=%v", open, err)
	}
	bad := WeekHours{Monday: DayHours{Open: "9am", Close: "18:00"}, Tuesday: DayHours{Closed: true}}
	open, _, err := IsOpen(bad, loc, now)
	if !open || !errors.Is(err, ErrInvalidHours) {
		t.Fatalf("invalid hours: open=%v err=%v", open, err)
	}
	same := WeekHours{Monday: DayHours{Open: "09:00", Close: "09:00"}, Tuesday: DayHours{Closed: true}}
	if open, _, err := IsOpen(same, loc, now); !open || !errors.Is(err, ErrInvalidHours) {
		t.Fatalf("open==close: open=%v err=%v", open, err)
	}
}

func TestBusinessHours_ValidateAcceptsOvernightRejectsEqual(t *testing.T) {
	b := DefaultBusiness()
	b.Name = "Bar"
	b.Hours.Friday = DayHours{Open: "20:00", Close: "02:00"}
	if err := b.Validate(); err != nil {
		t.Fatalf("overnight range rejected: %v", err)
	}
	loc := time.UTC
	// Friday 2026-12-11 23:00 is open; Saturday 03:00 is past the overnight close.
	if open, _, err := IsOpen(b.Hours, loc, time.Date(2026, 12, 12, 1, 0, 0, 0, loc)); err != nil || !open {
		t.Fatalf("IsOpen must agree with validation: open=%v err=%v", open, err)
	}
	b.Hours.Friday = DayHours{Open: "09:00", Close: "09:00"}
	if err := b.Validate(); err == nil {
		t.Fatal("open == close accepted")
	}
}
