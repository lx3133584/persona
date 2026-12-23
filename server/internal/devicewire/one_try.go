package devicewire

import "context"

type oneTryKey struct{}

// WithOneTry marks a call that is right only now: its caller looked at something just before it, which can be another by
// the time a machine that restarts, or connects again, is ready. When the machine has not started on it the caller is told
// so, instead of the call waiting to be made again.
func WithOneTry(ctx context.Context) context.Context {
	return context.WithValue(ctx, oneTryKey{}, true)
}

// OneTry reports whether the call was marked by WithOneTry.
func OneTry(ctx context.Context) bool {
	once, _ := ctx.Value(oneTryKey{}).(bool)
	return once
}
