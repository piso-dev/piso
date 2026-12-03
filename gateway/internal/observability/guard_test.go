package observability

import (
	"testing"
	"time"
)

func TestParseTimeReadsEveryFormatTheBackendsUse(t *testing.T) {
	want := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	cases := map[string]string{
		"rfc3339":        "2023-11-14T22:13:20Z",
		"rfc3339 offset": "2023-11-14T23:13:20+01:00",
		"seconds":        "1700000000",
		"milliseconds":   "1700000000000",
		"microseconds":   "1700000000000000",
		"nanoseconds":    "1700000000000000000",
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseTime(value)
			if err != nil {
				t.Fatalf("ParseTime(%q): %v", value, err)
			}
			if !got.Equal(want) {
				t.Errorf("ParseTime(%q) = %s, want %s", value, got, want)
			}
		})
	}
}

func TestParseTimeRejectsNonsense(t *testing.T) {
	for _, value := range []string{"", "yesterday", "2023-13-40"} {
		if _, err := ParseTime(value); err == nil {
			t.Errorf("ParseTime(%q) was accepted", value)
		}
	}
}

func TestWindowClampsRatherThanRejectsAWideRange(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(30 * 24 * time.Hour)
	gotFrom, gotTo, clamped, err := Window(from, to, LogsMaxRange)
	if err != nil {
		t.Fatalf("Window: %v", err)
	}
	if !clamped {
		t.Fatal("expected the range to be clamped")
	}
	if gotTo.Sub(gotFrom) != LogsMaxRange {
		t.Errorf("range = %s, want %s", gotTo.Sub(gotFrom), LogsMaxRange)
	}
	if !gotTo.Equal(to) {
		t.Errorf("clamping moved the end: %s", gotTo)
	}
}

func TestWindowRefusesAnInvertedRange(t *testing.T) {
	from := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if _, _, _, err := Window(from, from.Add(-time.Hour), LogsMaxRange); err == nil {
		t.Fatal("expected an inverted range to be refused")
	}
}

func TestStepForKeepsARangeQueryUnderThePointCap(t *testing.T) {
	span := MetricsMaxRange
	step := StepFor(span, MetricsMaxPoints)
	if got := PointsFor(span, step); got > MetricsMaxPoints {
		t.Errorf("step %s yields %d points, over the %d cap", step, got, MetricsMaxPoints)
	}
	if step < time.Second {
		t.Errorf("step = %s, below one second", step)
	}
	if small := StepFor(30*time.Second, MetricsMaxPoints); small != time.Second {
		t.Errorf("short range step = %s, want one second", small)
	}
}

func TestClampLimit(t *testing.T) {
	cases := []struct{ in, def, max, want int }{
		{0, DefaultLimit, MaxLimit, DefaultLimit},
		{-5, DefaultLimit, MaxLimit, DefaultLimit},
		{10, DefaultLimit, MaxLimit, 10},
		{MaxLimit + 1, DefaultLimit, MaxLimit, MaxLimit},
	}
	for _, tc := range cases {
		if got := ClampLimit(tc.in, tc.def, tc.max); got != tc.want {
			t.Errorf("ClampLimit(%d, %d, %d) = %d, want %d", tc.in, tc.def, tc.max, got, tc.want)
		}
	}
}
