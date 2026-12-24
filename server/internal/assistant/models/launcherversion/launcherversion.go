// Package launcherversion holds a request to the one version of a launcher it is meant for: what the user was shown when
// they were asked is what is deleted, or nothing is.
//
//persona:layer library
package launcherversion

import (
	"context"
	"strconv"
	"time"
)

type onlyKey struct{}

// Of names the version of a launcher made at created and last saved at updated. It changes with every save, one of its
// key alone too, and when the launcher is deleted and made again under its name. "" stands for no such launcher.
func Of(created, updated time.Time) string {
	return strconv.FormatInt(created.UnixNano(), 36) + "." + strconv.FormatInt(updated.UnixNano(), 36)
}

// Only is ctx for a request that may delete the launcher only while it is at version.
func Only(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, onlyKey{}, version)
}

// Fits says whether the request of ctx may delete the launcher at version; one that Only did not make may at any.
func Fits(ctx context.Context, version string) bool {
	want, ok := ctx.Value(onlyKey{}).(string)
	return !ok || want == version
}
