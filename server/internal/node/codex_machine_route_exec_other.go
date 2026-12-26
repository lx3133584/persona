//go:build !unix

package node

import "os"

func trustedWrapperOwner(os.FileInfo) bool { return false }

func untrustedOwner(os.FileInfo) routeRule { return "has an owner that cannot be checked" }
