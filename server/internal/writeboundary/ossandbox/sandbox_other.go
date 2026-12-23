//go:build !linux

package ossandbox

import (
	"errors"
	"os"
)

func replaceWithRestrictedProcess(_ []string, _ *os.File, _ []string) error {
	return errors.New("Landlock is only available on Linux")
}

func sharedTerminals() uint64 { return 0 }

func ownTerminals(uint64) (*os.File, error) {
	return nil, errors.New("terminals of its own are only available on Linux")
}
