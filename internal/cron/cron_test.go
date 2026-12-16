package cron

import (
	"testing"
	"time"
)

func TestParseAndNext(t *testing.T) {
	utc := time.UTC
	cases := []struct {
		name  string
		expr  string
		after time.Time
		want  time.Time
	}{
		{
			name:  "daily at 04:00 same day",
			expr:  "0 4 * * *",
			after: time.Date(2026, 12, 16, 3, 59, 59, 0, utc),
			want:  time.Date(2026, 12, 16, 4, 0, 0, 0, utc),
		},
		{
			name:  "daily at 04:00 strictly after exact match",
			expr:  "0 4 * * *",
			after: time.Date(2026, 12, 16, 4, 0, 0, 0, utc),
			want:  time.Date(2026, 12, 17, 4, 0, 0, 0, utc),
		},
		{
			name:  "weekly sunday shorthand",
			expr:  "@weekly",
			after: time.Date(2026, 12, 16, 12, 0, 0, 0, utc), // Wednesday
			want:  time.Date(2026, 12, 20, 0, 0, 0, 0, utc),  // Sunday
		},
		{
			name:  "hourly shorthand",
			expr:  "@hourly",
			after: time.Date(2026, 12, 16, 12, 15, 0, 0, utc),
			want:  time.Date(2026, 12, 16, 13, 0, 0, 0, utc),
		},
		{
			name:  "daily shorthand",
			expr:  "@daily",
			after: time.Date(2026, 12, 16, 12, 15, 0, 0, utc),
			want:  time.Date(2026, 12, 17, 0, 0, 0, 0, utc),
		},
		{
			name:  "step minutes",
			expr:  "*/15 * * * *",
			after: time.Date(2026, 12, 16, 12, 15, 1, 0, utc),
			want:  time.Date(2026, 12, 16, 12, 30, 0, 0, utc),
		},
		{
			name:  "sunday as 7 and range 5-7",
			expr:  "30 2 * * 5-7",
			after: time.Date(2026, 12, 19, 3, 0, 0, 0, utc),  // Saturday after 02:30
			want:  time.Date(2026, 12, 20, 2, 30, 0, 0, utc), // Sunday
		},
		{
			name:  "named month and dow",
			expr:  "0 6 * jan mon",
			after: time.Date(2026, 12, 31, 23, 0, 0, 0, utc),
			want:  time.Date(2027, 1, 4, 6, 0, 0, 0, utc), // first Monday of Jan 2027
		},
		{
			name:  "both dom and dow restricted uses OR",
			expr:  "0 5 15 * mon",
			after: time.Date(2026, 12, 13, 10, 0, 0, 0, utc), // Sunday
			want:  time.Date(2026, 12, 14, 5, 0, 0, 0, utc),  // Monday (matches dow)
		},
		{
			name:  "stepped wildcard dom */1 with dow uses AND (Vixie)",
			expr:  "0 4 */1 * mon",
			after: time.Date(2026, 12, 15, 10, 0, 0, 0, utc), // Tuesday
			want:  time.Date(2026, 12, 21, 4, 0, 0, 0, utc),  // Monday only
		},
		{
			name:  "stepped wildcard dom */2 with dow uses AND (Vixie)",
			expr:  "0 4 */2 * mon",
			after: time.Date(2026, 12, 13, 10, 0, 0, 0, utc), // Dec 14 is Mon (even), Dec 21 is Mon (odd)
			want:  time.Date(2026, 12, 21, 4, 0, 0, 0, utc),
		},
		{
			name:  "wildcard list dom */2,10 with dow uses AND (Vixie)",
			expr:  "0 4 */2,10 * mon",
			after: time.Date(2026, 12, 9, 10, 0, 0, 0, utc), // Dec 10 is Thu (not Mon); Dec 14 is Mon (even); Dec 21 is Mon (odd)
			want:  time.Date(2026, 12, 21, 4, 0, 0, 0, utc),
		},
		{
			name:  "explicit full range 1-31 with dow uses OR",
			expr:  "0 4 1-31 * mon",
			after: time.Date(2026, 12, 15, 10, 0, 0, 0, utc), // Tuesday
			want:  time.Date(2026, 12, 16, 4, 0, 0, 0, utc),  // Wednesday matches 1-31
		},
		{
			name:  "leap day",
			expr:  "0 0 29 2 *",
			after: time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2028, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:  "leap day across century non-leap year 2100",
			expr:  "0 0 29 2 *",
			after: time.Date(2096, 3, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2104, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:  "leap-day sunday 28-year gap (2032 to 2060)",
			expr:  "0 0 29 2 */7",
			after: time.Date(2032, 3, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2060, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:  "leap-day sunday 40-year century gap (2088 to 2128)",
			expr:  "0 0 29 2 */7",
			after: time.Date(2088, 3, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2128, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:  "list and stepped range",
			expr:  "5,10-20/5 8 * * *",
			after: time.Date(2026, 12, 16, 8, 5, 0, 0, utc),
			want:  time.Date(2026, 12, 16, 8, 10, 0, 0, utc),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sched, err := Parse(tc.expr)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.expr, err)
			}
			got := sched.Next(tc.after)
			if !got.Equal(tc.want) {
				t.Fatalf("Next(%v) = %v, want %v", tc.after, got, tc.want)
			}
		})
	}
}

func TestNextDSTTransitions(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("America/New_York tzdata unavailable: %v", err)
	}

	// DST fall-back: 2026-11-01 01:00 EDT -> 01:00 EST -> 04:00 EST.
	daily4, err := Parse("0 4 * * *")
	if err != nil {
		t.Fatal(err)
	}
	beforeFallback := time.Date(2026, 11, 1, 0, 30, 0, 0, ny)
	got := daily4.Next(beforeFallback)
	want := time.Date(2026, 11, 1, 4, 0, 0, 0, ny)
	if !got.Equal(want) {
		t.Fatalf("fall-back 04:00: Next(%v) = %v, want %v", beforeFallback, got, want)
	}

	// Repeated hour during fall-back: strictly increasing from 01:30 EST (second occurrence).
	hourly130, err := Parse("30 1 * * *")
	if err != nil {
		t.Fatal(err)
	}
	first0130 := time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(time.Hour) // 01:30 EDT
	second0130 := first0130.Add(time.Hour)                              // 01:30 EST
	if got := hourly130.Next(first0130); !got.Equal(second0130) || !got.After(first0130) {
		t.Fatalf("fall-back repeated hour: Next(%v) = %v, want %v", first0130, got, second0130)
	}
	nextDay0130 := time.Date(2026, 11, 2, 1, 30, 0, 0, ny)
	if got := hourly130.Next(second0130); !got.Equal(nextDay0130) || !got.After(second0130) {
		t.Fatalf("fall-back after second 01:30: Next(%v) = %v, want %v", second0130, got, nextDay0130)
	}

	// DST spring-forward: 2026-03-08 02:00 jumps to 03:00 EDT.
	beforeSpring := time.Date(2026, 3, 8, 1, 30, 0, 0, ny)
	if got := daily4.Next(beforeSpring); !got.Equal(time.Date(2026, 3, 8, 4, 0, 0, 0, ny)) {
		t.Fatalf("spring-forward 04:00: got %v", got)
	}
	// Non-existent 02:30 on spring-forward day skips cleanly to next day's 02:30 EDT.
	at0230, err := Parse("30 2 * * *")
	if err != nil {
		t.Fatal(err)
	}
	wantNext0230 := time.Date(2026, 3, 9, 2, 30, 0, 0, ny)
	if got := at0230.Next(beforeSpring); !got.Equal(wantNext0230) {
		t.Fatalf("spring-forward skipped 02:30: Next(%v) = %v, want %v", beforeSpring, got, wantNext0230)
	}

	// Skipped midnight (America/Sao_Paulo 2018-11-04 00:00 -> 01:00).
	if sp, err := time.LoadLocation("America/Sao_Paulo"); err == nil {
		midnight, err := Parse("0 0 * * *")
		if err != nil {
			t.Fatal(err)
		}
		beforeMid := time.Date(2018, 11, 3, 23, 30, 0, 0, sp)
		gotMid := midnight.Next(beforeMid)
		wantMid := time.Date(2018, 11, 5, 0, 0, 0, 0, sp)
		if !gotMid.Equal(wantMid) || !gotMid.After(beforeMid) {
			t.Fatalf("skipped midnight: Next(%v) = %v, want %v", beforeMid, gotMid, wantMid)
		}
	}
}

func TestNextPreservesTimezone(t *testing.T) {
	tz := time.FixedZone("MSK", 3*3600)
	sched, err := Parse("0 4 * * *")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, 12, 16, 2, 30, 0, 0, tz)
	got := sched.Next(after)
	want := time.Date(2026, 12, 16, 4, 0, 0, 0, tz)
	if !got.Equal(want) || got.Location() != tz {
		t.Fatalf("Next = %v (%v), want %v (%v)", got, got.Location(), want, tz)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"0 4 * *",
		"0 4 * * * *",
		"60 4 * * *",
		"0 24 * * *",
		"0 4 0 * *",
		"0 4 32 * *",
		"0 4 * 13 *",
		"0 4 * * 8",
		"*/0 * * * *",
		"10-5 * * * *",
		"1,,2 * * * *",
		"0 0 31 2 *", // Feb 31 never exists
		"0 0 31 4 *", // Apr 31 never exists
		"@yearly_nope",
	}
	for _, expr := range bad {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", expr)
		}
	}
}
