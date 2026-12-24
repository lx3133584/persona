package devicewire

import "context"

// ReadSource is who a conversation read (session.items) was made for, as the manager counts them per computer. The
// zero value is a read nobody named.
type ReadSource string

const (
	ReadSourceWeb   ReadSource = "web"
	ReadSourcePhone ReadSource = "phone" // the apps: iPhone, iPad, Watch, Vision Pro, Android
	ReadSourceSync  ReadSource = "sync"  // the assistant copying conversations into its durable history
	ReadSourceOther ReadSource = "other"
)

// Valid reports whether s is a defined ReadSource value.
func (s ReadSource) Valid() bool {
	switch s {
	case ReadSourceWeb, ReadSourcePhone, ReadSourceSync, ReadSourceOther:
		return true
	}
	return false
}

type readSourceKey struct{}

// WithReadSource names who the conversation reads made with ctx are for. A source this build does not know leaves ctx
// as it is.
func WithReadSource(ctx context.Context, source ReadSource) context.Context {
	if !source.Valid() {
		return ctx
	}
	return context.WithValue(ctx, readSourceKey{}, source)
}

// ReadSourceOf is what WithReadSource named, ReadSourceOther when nothing was.
func ReadSourceOf(ctx context.Context) ReadSource {
	if source, ok := ctx.Value(readSourceKey{}).(ReadSource); ok {
		return source
	}
	return ReadSourceOther
}
