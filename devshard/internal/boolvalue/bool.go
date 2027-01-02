package boolvalue

import (
	"fmt"
	"strings"
)

func Parse(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "f", "false", "no", "off":
		return false, nil
	case "1", "t", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf(
			"invalid boolean value %q; use empty/0/f/false/no/off for false or 1/t/true/yes/on for true",
			raw,
		)
	}
}
