package sync

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

func formatFloat(val float64) string {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return ""
	}
	if math.Trunc(val) == val && val >= -9e18 && val <= 9e18 {
		return strconv.FormatInt(int64(val), 10)
	}
	return strconv.FormatFloat(val, 'f', -1, 64)
}

// formatID formats a JSON-decoded scalar ID or text value (string,
// json.Number, float64, integer) as a decimal string without scientific
// notation. Nil, "<nil>", NaN/Inf, and unsupported composite types return "".
func formatID(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		if val == nilStr {
			return ""
		}
		return val
	case json.Number:
		return val.String()
	case float64:
		return formatFloat(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case uint:
		return strconv.FormatUint(uint64(val), 10)
	default:
		return ""
	}
}

// mapStr extracts a scalar value from a map as a string via formatID,
// returning "" when the map is nil or the key is missing/null.
func mapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	return formatID(m[key])
}

// coerceTextPtr converts a JSON-decoded scalar value to *string for Postgres
// TEXT columns, returning nil for null, empty, or unsupported values so pgx
// never receives a raw float64 or composite type for a TEXT bind.
func coerceTextPtr(v any) *string {
	s := formatID(v)
	if s == "" {
		return nil
	}
	return &s
}

// coerceDatePtr normalizes a nullable date string for Postgres DATE columns,
// converting empty or whitespace-only strings to nil so Postgres never rejects
// "" as an invalid DATE literal.
func coerceDatePtr(s *string) *string {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// coerceNewsUpdated converts Sleeper's polymorphic news_updated epoch-ms field
// into a UTC time.Time for Postgres TIMESTAMPTZ, returning nil for null or
// unsupported types instead of passing raw any to pgx.
func coerceNewsUpdated(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return time.UnixMilli(int64(x)).UTC()
	case int64:
		return time.UnixMilli(x).UTC()
	case int:
		return time.UnixMilli(int64(x)).UTC()
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return time.UnixMilli(n).UTC()
		}
		return nil
	case time.Time:
		return x.UTC()
	default:
		return nil
	}
}

// coerceTimestamp converts a JSON-decoded timestamp (ISO-8601/date string,
// time.Time, or epoch-ms number) to *time.Time for Postgres TIMESTAMPTZ
// columns, returning nil when absent or unparseable.
func coerceTimestamp(v any) *time.Time {
	switch x := v.(type) {
	case nil:
		return nil
	case time.Time:
		t := x.UTC()
		return &t
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return nil
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
			"2006-01-02",
		} {
			if parsed, err := time.Parse(layout, trimmed); err == nil {
				t := parsed.UTC()
				return &t
			}
		}
		return nil
	default:
		if ts, ok := coerceNewsUpdated(x).(time.Time); ok {
			return &ts
		}
		return nil
	}
}

func parseIntString(s string) *int {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	if n, err := strconv.Atoi(trimmed); err == nil {
		return &n
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		n := int(math.Round(f))
		return &n
	}
	return nil
}

// toInt coerces a JSON-decoded numeric or numeric-string value to *int for
// Postgres INTEGER columns, returning nil when absent or unparseable. A
// fractional value is rounded, whether it arrives as a number or as a string.
func toInt(v any) *int {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil
		}
		n := int(math.Round(val))
		return &n
	case int:
		return &val
	case int64:
		n := int(val)
		return &n
	case string:
		return parseIntString(val)
	case json.Number:
		return parseIntString(val.String())
	default:
		return nil
	}
}

// getStrFromMap extracts a scalar map entry as *string via coerceTextPtr.
func getStrFromMap(m map[string]any, key string) *string {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	return coerceTextPtr(v)
}
