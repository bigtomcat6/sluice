package targetgroup

import (
	"fmt"
	"regexp"
	"time"
)

// instantPattern is RFC3339 with a mandatory offset or Z, two digits for every
// date/time field, a dot fractional separator (at most nanoseconds), and a
// numeric offset with independently valid hour/minute components. Go's
// time.Parse is intentionally lax about single-digit fields and commas, so the
// spelling is checked before parsing.
var instantPattern = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{1,9}))?(Z|([+-])([0-9]{2}):([0-9]{2}))$`)

// ParseInstant parses one strict RFC3339Nano instant. It never accepts a local
// clock without an offset, lower-case separators, comma fractions, single-digit
// fields, or an out-of-range numeric offset component.
func ParseInstant(value string) (time.Time, error) {
	if len(value) > 35 {
		return time.Time{}, fmt.Errorf("invalid instant")
	}
	match := instantPattern.FindStringSubmatch(value)
	if match == nil {
		return time.Time{}, fmt.Errorf("invalid instant")
	}
	if match[4] > "23" || match[5] > "59" || match[6] > "59" {
		return time.Time{}, fmt.Errorf("invalid instant")
	}
	if match[9] != "" {
		if match[10] > "23" || match[11] > "59" {
			return time.Time{}, fmt.Errorf("invalid instant")
		}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid instant")
	}
	return parsed, nil
}
