package supervisepure

import (
	"strconv"
	"strings"
	"time"
)

// ParkDuration reads a duration that may count days ("3d", "2d12h"), which time.ParseDuration does not.
func ParkDuration(raw string) (time.Duration, bool) {
	days, rest, hasDays := strings.Cut(raw, "d")
	if !hasDays {
		d, err := time.ParseDuration(raw)
		return d, err == nil
	}
	n, err := strconv.Atoi(days)
	if err != nil || n < 0 || n > 365 {
		return 0, false
	}
	d := time.Duration(n) * 24 * time.Hour
	if rest != "" {
		more, err := time.ParseDuration(rest)
		if err != nil || more < 0 {
			return 0, false
		}
		d += more
	}
	return d, true
}
