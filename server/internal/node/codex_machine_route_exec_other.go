//go:build !unix

package node

import "os"

func trustedWrapperOwner(os.FileInfo) bool { return false }
