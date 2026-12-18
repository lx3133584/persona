//go:build !unix

package node

import "os"

const agyProfileAllowsLegacyStateSymlink = false

func agyProfileOwnedByCurrentUser(os.FileInfo) bool { return false }
