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

// untrustedOwner says what is wrong with an owner trustedWrapperOwner refused. A sandbox with its own user namespace shows every
// account but this one as nobody, root's files included.
func untrustedOwner(info os.FileInfo) routeRule {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == 65534 {
		return "belongs to nobody, not to root or this user; root's files look like this inside a sandbox, so start Codex from outside it"
	}
	return "does not belong to root or this user"
}
