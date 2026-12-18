//go:build unix

package node

import (
	"os"
	"syscall"
)

const agyProfileAllowsLegacyStateSymlink = true

func agyProfileOwnedByCurrentUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}
