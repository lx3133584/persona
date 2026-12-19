//go:build unix

package node

import (
	"os"
	"syscall"
)

func trustedWrapperOwner(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == 0 || st.Uid == uint32(os.Geteuid())
}
