package sync

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// Every Go type that a decoded JSON value or a constant can have.
func TestFormatIDNumberTypes(t *testing.T) {
	for _, tt := range []struct {
		in   any
		want string
	}{
		{int(-4), "-4"},
		{int32(math.MinInt32), "-2147483648"},
		{int64(math.MaxInt64), "9223372036854775807"},
		{uint(7), "7"},
		{uint64(math.MaxUint64), "18446744073709551615"},
		{json.Number("1000000000000000001"), "1000000000000000001"},
		{float64(1e19), "10000000000000000000"}, // too large for int64, still no exponent
		{0.25, "0.25"},
		{math.NaN(), ""},
		{math.Inf(-1), ""},
		{true, ""},
		{[]any{"4046"}, ""},
	} {
		if got := formatID(tt.in); got != tt.want {
			t.Errorf("formatID(%T %v) = %q, want %q", tt.in, tt.in, got, tt.want)
		}
	}
	if got := mapStr(nil, "id"); got != "" {
		t.Errorf("mapStr of a nil map = %q", got)
	}
}

func TestToIntNumberTypes(t *testing.T) {
	for _, tt := range []struct {
		in   any
		want int
	}{
		{int(3), 3},
		{int64(-9), -9},
		{json.Number("41"), 41},
		{json.Number("41.5"), 42},
		{" 12 ", 12},
		{"-2.5", -3},
		{-2.5, -3}, // a number rounds like the same number in a string
	} {
		if got := toInt(tt.in); got == nil || *got != tt.want {
			t.Errorf("toInt(%T %v) = %v, want %d", tt.in, tt.in, got, tt.want)
		}
	}
	for _, in := range []any{nil, math.NaN(), math.Inf(1), "", "  ", "NaN", "Inf", "n/a", true, map[string]any{}} {
		if got := toInt(in); got != nil {
			t.Errorf("toInt(%T %v) = %d, want nil", in, in, *got)
		}
	}
}

func TestCoerceTimestampInputs(t *testing.T) {
	const epochMs = 1790000000123
	moment := time.UnixMilli(epochMs).UTC()
	eastern := time.FixedZone("EST", -5*60*60)
	for name, tt := range map[string]struct {
		in   any
		want time.Time
	}{
		"RFC 3339 with offset": {"2026-12-20T23:30:00-05:00", time.Date(2026, 12, 21, 4, 30, 0, 0, time.UTC)},
		"fractional seconds":   {"2026-12-20T05:00:00.5Z", time.Date(2026, 12, 20, 5, 0, 0, 500_000_000, time.UTC)},
		"without zone":         {"2026-12-20T05:00:00", time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)},
		"SQL style":            {" 2026-12-20 05:00:00 ", time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)},
		"date":                 {"2026-12-20", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)},
		"time.Time":            {moment.In(eastern), moment},
		"epoch float64":        {float64(epochMs), moment},
		"epoch int":            {int(epochMs), moment},
		"epoch int64":          {int64(epochMs), moment},
		"epoch json.Number":    {json.Number("1790000000123"), moment},
	} {
		got := coerceTimestamp(tt.in)
		if got == nil || !got.Equal(tt.want) || got.Location() != time.UTC {
			t.Errorf("%s: got %v, want %v", name, got, tt.want)
		}
	}
	for _, in := range []any{nil, "", "  ", "yesterday", math.NaN(), math.Inf(1), json.Number("1.5"), true} {
		if got := coerceTimestamp(in); got != nil {
			t.Errorf("coerceTimestamp(%T %v) = %v, want nil", in, in, got)
		}
	}
	if got, ok := coerceNewsUpdated(moment.In(eastern)).(time.Time); !ok || !got.Equal(moment) || got.Location() != time.UTC {
		t.Errorf("coerceNewsUpdated(time.Time) = %v, want %v in UTC", got, moment)
	}
}
