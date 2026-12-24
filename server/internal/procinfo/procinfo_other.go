//go:build !linux && !darwin

package procinfo

import "time"

// exactBootTime is only needed on Linux.
func exactBootTime() (time.Time, bool) { return time.Time{}, false }

// Parent: not known here.
func Parent(int) (int, error) { return 0, ErrUnknown }
