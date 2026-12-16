// Package cron parses standard 5-field cron expressions and computes next run times.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule represents a parsed 5-field cron expression (minute, hour, day-of-month,
// month, day-of-week).
type Schedule struct {
	minute  uint64 // bits 0..59
	hour    uint32 // bits 0..23
	dom     uint32 // bits 1..31
	month   uint16 // bits 1..12
	dow     uint8  // bits 0..6 (0 = Sunday)
	domStar bool   // true when DOM field is "*" or "*/n" (Vixie DOM_STAR)
	dowStar bool   // true when DOW field is "*" or "*/n" (Vixie DOW_STAR)
}

var shorthands = map[string]string{
	"@hourly":   "0 * * * *",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@weekly":   "0 0 * * 0",
	"@monthly":  "0 0 1 * *",
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// Parse parses a 5-field cron expression or @hourly/@daily/@midnight/@weekly/@monthly.
func Parse(expr string) (*Schedule, error) {
	s := strings.TrimSpace(expr)
	if s == "" {
		return nil, fmt.Errorf("cron expression is empty")
	}
	if expanded, ok := shorthands[strings.ToLower(s)]; ok {
		s = expanded
	}
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression %q must have 5 fields (min hour dom month dow)", expr)
	}
	minute, err := parseField(fields[0], 0, 59, nil)
	if err != nil {
		return nil, fmt.Errorf("cron minute %q: %w", fields[0], err)
	}
	hour, err := parseField(fields[1], 0, 23, nil)
	if err != nil {
		return nil, fmt.Errorf("cron hour %q: %w", fields[1], err)
	}
	dom, err := parseField(fields[2], 1, 31, nil)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-month %q: %w", fields[2], err)
	}
	month, err := parseField(fields[3], 1, 12, monthNames)
	if err != nil {
		return nil, fmt.Errorf("cron month %q: %w", fields[3], err)
	}
	dowBits, err := parseField(fields[4], 0, 7, dowNames)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-week %q: %w", fields[4], err)
	}
	if dowBits&(1<<7) != 0 {
		dowBits = (dowBits &^ (1 << 7)) | 1 // 7 is an alias for 0 (Sunday)
	}

	sched := &Schedule{
		minute:  minute,
		hour:    uint32(hour),
		dom:     uint32(dom),
		month:   uint16(month),
		dow:     uint8(dowBits),
		domStar: isStarField(fields[2]),
		dowStar: isStarField(fields[4]),
	}
	// Verify that at least one calendar date matches (catches impossible dates like Feb 31).
	if sched.Next(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return nil, fmt.Errorf("cron expression %q never matches any calendar date", expr)
	}
	return sched, nil
}

// isStarField reports whether a day field uses Vixie wildcard semantics (leading "*").
func isStarField(field string) bool {
	return strings.HasPrefix(field, "*")
}

// Next returns the first scheduled time strictly after after, in after's location.
// It advances monotonically along the absolute timeline so DST transitions can never
// loop or move backwards. Returns the zero time if no match exists within 40 years
// (the maximum gap between matching leap-day weekdays across century non-leap years).
func (s *Schedule) Next(after time.Time) time.Time {
	loc := after.Location()
	// Start at the next whole minute strictly after `after` on the absolute timeline.
	t := after.In(loc).Truncate(time.Minute)
	if !t.After(after) {
		t = t.Add(time.Minute)
	}
	if sec := t.Second(); sec != 0 || t.Nanosecond() != 0 {
		t = t.Add(time.Duration(60-sec)*time.Second - time.Duration(t.Nanosecond()))
	}
	limitYear := t.Year() + 40

	for t.Year() <= limitYear {
		if s.month&(1<<uint(t.Month())) == 0 {
			next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			if next.After(t) {
				t = next
			} else {
				t = t.Add(time.Hour)
			}
			continue
		}
		if !s.dayMatches(t) {
			next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			if next.After(t) {
				t = next
			} else {
				t = t.Add(time.Hour)
			}
			continue
		}
		if s.hour&(1<<uint(t.Hour())) == 0 {
			// Advance strictly forward along the absolute timeline without reconstructing
			// via time.Date, which would snap back to the first occurrence on DST fall-back.
			if m := t.Minute(); m != 0 {
				t = t.Add(time.Duration(60-m) * time.Minute)
			} else {
				t = t.Add(time.Hour)
			}
			continue
		}
		if s.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (s *Schedule) dayMatches(t time.Time) bool {
	domMatch := s.dom&(1<<uint(t.Day())) != 0
	dowMatch := s.dow&(1<<uint(t.Weekday())) != 0
	if s.domStar || s.dowStar {
		// Vixie cron: if either day field starts with "*", both fields must match.
		return domMatch && dowMatch
	}
	// When both DOM and DOW are explicitly restricted, either match suffices.
	return domMatch || dowMatch
}

func parseField(field string, minVal, maxVal int, names map[string]int) (uint64, error) {
	var bits uint64
	for part := range strings.SplitSeq(field, ",") {
		if part == "" {
			return 0, fmt.Errorf("empty list element")
		}
		rangeStr, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("invalid step %q", stepStr)
			}
			step = n
		}

		var start, end int
		switch {
		case rangeStr == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangeStr, "-"):
			a, b, _ := strings.Cut(rangeStr, "-")
			var err error
			if start, err = parseAtom(a, minVal, maxVal, names); err != nil {
				return 0, err
			}
			if end, err = parseAtom(b, minVal, maxVal, names); err != nil {
				return 0, err
			}
			if start > end {
				return 0, fmt.Errorf("range start %d exceeds end %d", start, end)
			}
		default:
			var err error
			if start, err = parseAtom(rangeStr, minVal, maxVal, names); err != nil {
				return 0, err
			}
			if hasStep {
				end = maxVal
			} else {
				end = start
			}
		}

		for v := start; v <= end; v += step {
			bits |= 1 << uint(v)
		}
	}
	if bits == 0 {
		return 0, fmt.Errorf("matches no values")
	}
	return bits, nil
}

func parseAtom(s string, minVal, maxVal int, names map[string]int) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty value")
	}
	if names != nil {
		if v, ok := names[strings.ToLower(s)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", s)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range %d..%d", v, minVal, maxVal)
	}
	return v, nil
}
