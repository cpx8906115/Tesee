// Package boolx is the single boolean-setting parser. Call sites
// previously used four different semantics (=="1"/"true" only,
// !="0"/"false", EqualFold variants, web's =="1" alone), so the
// same stored value could read differently per page. Canonical:
// true = 1/true/yes/y/on/t, false = 0/false/no/n/off/f, "" (unset) and
// anything else falls back to the caller's default (preserving
// each setting's default-on/default-off behaviour, including
// garbage values, exactly as before).
package boolx

import (
	"encoding/json"
	"strings"
)

// Parse interprets v as a boolean setting, def for unrecognized.
func Parse(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on", "t":
		return true
	case "0", "false", "no", "n", "off", "f":
		return false
	}
	return def
}

// ParseAny interprets JSON-ish values (bool/number/string).
func ParseAny(v any, def bool) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	case string:
		return Parse(t, def)
	}
	return def
}
