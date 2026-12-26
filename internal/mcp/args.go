package mcp

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// missingRequired returns the names of any InputSchema "required" fields not
// present in args (or set to nil or a whitespace-only string), so tools/call
// can reject an incomplete call up front instead of letting the handler run
// with silently-defaulted zero values.
func missingRequired(schema, args map[string]any) []string {
	required := requiredFields(schema)
	if len(required) == 0 {
		return nil
	}
	var missing []string
	for _, name := range required {
		if isMissingArg(args, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func requiredFields(schema map[string]any) []string {
	raw, ok := schema[schemaRequired]
	if !ok {
		return nil
	}
	switch req := raw.(type) {
	case []string:
		return req
	case []any:
		out := make([]string, 0, len(req))
		for _, item := range req {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func isMissingArg(args map[string]any, name string) bool {
	val, ok := args[name]
	if !ok || val == nil {
		return true
	}
	if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
		return true
	}
	return false
}

// invalidArgs describes the arguments whose JSON type is not the one their
// InputSchema property declares, sorted by name. The helpers below turn such a
// value into 0, false or an empty list, so without this check "week": "5" asks
// for week 0 and "adds": [null] leaves a roster move half done. A null or blank
// argument counts as omitted, as in missingRequired.
func invalidArgs(schema, args map[string]any) []string {
	props, ok := schema[schemaProperties].(map[string]any)
	if !ok {
		return nil
	}
	var invalid []string
	for name, val := range args {
		prop, declared := props[name].(map[string]any)
		if !declared || isMissingArg(args, name) {
			continue
		}
		if want := expectedType(prop, val); want != "" {
			invalid = append(invalid, name+" must be "+want)
		}
	}
	slices.Sort(invalid)
	return invalid
}

// expectedType names the type a property declares when val does not have it,
// and returns "" when it does.
func expectedType(prop map[string]any, val any) string {
	switch prop[schemaType] {
	case schemaTypeString:
		if !isStringArg(val) {
			return "a string"
		}
	case schemaTypeInteger:
		if _, ok := parseInt(val); !ok {
			return "an integer"
		}
	case schemaTypeNumber:
		if _, ok := parseFloat(val); !ok {
			return "a number"
		}
	case schemaTypeBoolean:
		if _, ok := val.(bool); !ok {
			return "a boolean"
		}
	case schemaTypeArray:
		if !isStringListArg(val) {
			return "an array of strings"
		}
	}
	return ""
}

// isStringArg reports whether val can stand for a string argument: a string, or
// an id sent as a number that is small enough to have kept all its digits. Long
// ids, such as a league_id, have to be sent as strings.
func isStringArg(val any) bool {
	if _, ok := val.(string); ok {
		return true
	}
	_, ok := parseInt(val)
	return ok
}

// isStringListArg reports whether val is an array of string arguments. A null
// item is not one: it stands for a value the caller failed to look up.
func isStringListArg(val any) bool {
	items, ok := val.([]any)
	return ok && !slices.ContainsFunc(items, func(item any) bool { return !isStringArg(item) })
}

// maxExactInt bounds the integers a JSON number can carry: from 2^53 on,
// decoding to float64 may have rounded the value to a neighbor.
const maxExactInt = 1 << 53

func parseInt(v any) (int, bool) {
	switch val := v.(type) {
	case int:
		return val, true
	case float64:
		if math.Trunc(val) != val || math.Abs(val) >= maxExactInt {
			return 0, false
		}
		return int(val), true
	default:
		return 0, false
	}
}

// parseFloat reads a finite number. Integers are numbers too.
func parseFloat(v any) (float64, bool) {
	switch val := v.(type) {
	case int:
		return float64(val), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, false
		}
		return val, true
	default:
		return 0, false
	}
}

// positionArg returns the position filter, or nil without one. The player table
// stores Sleeper's upper-case codes and queries match them exactly, so "qb"
// would find nobody.
func positionArg(args map[string]any) *string {
	pos := strings.ToUpper(strings.TrimSpace(getStr(args, paramPosition)))
	if pos == "" {
		return nil
	}
	return &pos
}

func getStr(m map[string]any, key string) string {
	if isMissingArg(m, key) {
		return ""
	}
	return argString(m[key])
}

// argString formats an argument as a string. fmt.Sprint alone would print a
// number of seven or more digits as "2.02610101e+08".
func argString(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func getInt(m map[string]any, key string, def int) int {
	if isMissingArg(m, key) {
		return def
	}
	return toInt(m[key])
}

func getBool(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return false
	}
	switch val := v.(type) {
	case bool:
		return val
	default:
		return false
	}
}

// getBoolDefault returns a boolean argument, or def when it is missing. It is for
// a flag whose historical behavior has to stay the default.
func getBoolDefault(m map[string]any, key string, def bool) bool {
	if isMissingArg(m, key) {
		return def
	}
	v, ok := m[key].(bool)
	if !ok {
		return def
	}
	return v
}

// optionalFloat returns a numeric argument, or nil when it is left out or is not
// a number.
func optionalFloat(m map[string]any, key string) *float64 {
	if isMissingArg(m, key) {
		return nil
	}
	f, ok := parseFloat(m[key])
	if !ok {
		return nil
	}
	return &f
}

// optionalSuperflex returns the superflex argument, or nil when the call leaves it
// out and the league's own format should decide.
func optionalSuperflex(m map[string]any) *bool {
	if v, ok := m[paramSuperflex].(bool); ok {
		return &v
	}
	return nil
}

func toInt(v any) int {
	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	default:
		return 0
	}
}

func toStrSlice(v any) []string {
	if v == nil {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(arr))
	for _, item := range arr {
		if item == nil {
			continue
		}
		result = append(result, argString(item))
	}
	return result
}
