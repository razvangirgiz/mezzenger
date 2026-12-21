package mcpserver

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Shared, flat MCP parameters. Store ranges are always [since, until).
type timeFilters struct {
	Since    string `json:"since,omitempty" jsonschema:"Start (inclusive). YYYY-MM-DD starts at local midnight. Also accepts YYYY-MM-DD HH:MM and RFC3339."`
	Until    string `json:"until,omitempty" jsonschema:"YYYY-MM-DD includes the entire local day (inclusive). A time (YYYY-MM-DD HH:MM or RFC3339) is an exclusive upper bound."`
	Timezone string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates and local times, e.g. Europe/Berlin. Defaults to server local. RFC3339 offsets take precedence."`
}

func (s *server) filterLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return s.loc, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, errors.New("timezone: use an IANA name such as Europe/Berlin or UTC")
	}
	return loc, nil
}

func (s *server) timeRange(f timeFilters) (int64, int64, error) {
	loc, err := s.filterLocation(f.Timezone)
	if err != nil {
		return 0, 0, err
	}
	return f.bounds(loc, 0)
}

// lower is a second inclusive start, e.g. the unread boundary in read_messages.
func (f timeFilters) bounds(loc *time.Location, lower int64) (int64, int64, error) {
	if f.Since != "" {
		ts, err := parseFilterTime(f.Since, loc, false)
		if err != nil {
			return 0, 0, fmt.Errorf("since: %w", err)
		}
		lower = max(lower, ts)
	}
	if f.Until == "" {
		return lower, 0, nil
	}
	upper, err := parseFilterTime(f.Until, loc, true)
	if err != nil {
		return 0, 0, fmt.Errorf("until: %w", err)
	}
	if upper <= lower {
		return 0, 0, errors.New("until must be later than since")
	}
	return lower, upper, nil
}

func parseFilterTime(value string, loc *time.Location, endDay bool) (int64, error) {
	value = strings.TrimSpace(value)
	if date, err := time.Parse(time.DateOnly, value); err == nil {
		// Advance the calendar date before resolving the local boundary. A local
		// day can be 23 or 25 hours, and in some zones midnight itself is skipped.
		if endDay {
			date = date.AddDate(0, 0, 1)
		}
		y, m, d := date.Date()
		start := time.Date(y, m, d, 0, 0, 0, 0, loc)
		if prev := start.Add(-time.Nanosecond); prev.Day() == d {
			// Midnight occurred twice and Date chose the second occurrence.
			// Use the earlier offset so the first hour remains in this day.
			_, offset := prev.Zone()
			start = date.Add(-time.Duration(offset) * time.Second)
		} else if start.Day() != d {
			// Go can normalize a missing midnight back into the previous day.
			if _, next := start.ZoneBounds(); !next.IsZero() {
				start = next
			}
		}
		return start.UnixMilli(), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("time %q: use RFC3339, YYYY-MM-DD HH:MM, or YYYY-MM-DD", value)
}
