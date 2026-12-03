package observability

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The backends disagree about time: VictoriaMetrics takes Unix seconds or
// RFC3339, Loki takes nanoseconds or RFC3339, Grafana annotations take epoch
// milliseconds, and GlitchTip takes ISO 8601. The tool layer accepts any of
// them and normalises to a single time.Time before a request is built, so a
// caller can reuse one remembered timestamp across every tool without
// converting it by hand.

// ParseTime reads a timestamp in any format the backends use. It accepts
// RFC3339 (with or without fractional seconds) and a bare integer, whose unit
// is inferred from its width: seconds, milliseconds, microseconds, or
// nanoseconds.
func ParseTime(value string) (time.Time, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return time.Time{}, fmt.Errorf("time is required")
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		switch {
		case len(s) <= 10: // seconds
			return time.Unix(n, 0).UTC(), nil
		case len(s) <= 13: // milliseconds
			return time.UnixMilli(n).UTC(), nil
		case len(s) <= 16: // microseconds
			return time.UnixMicro(n).UTC(), nil
		default: // nanoseconds
			return time.Unix(0, n).UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("time %q is not RFC3339 or a Unix timestamp", value)
}

// ParseOptionalTime reads a timestamp that may be absent, returning the zero
// time when the string is empty.
func ParseOptionalTime(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	return ParseTime(value)
}

// UnixSeconds renders a time the way VictoriaMetrics reads it.
func UnixSeconds(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

// UnixNanos renders a time the way Loki reads it.
func UnixNanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// UnixMillis renders a time the way Grafana annotations read it.
func UnixMillis(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

// RFC3339 renders a time the way GlitchTip reads it.
func RFC3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }
