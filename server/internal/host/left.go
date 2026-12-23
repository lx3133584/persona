package host

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"
)

// RestingShell is a host that can say a pane holds its shell at rest and nothing else: the shell in front, no job
// behind it or stopped, no output since it looked (Orca: terminal.inspectProcess's idleShellProven). The grace-period
// close asks it instead of the programs in front, which say nothing of the jobs behind the shell (#17039).
type RestingShell interface {
	PaneShellAtRest(ctx context.Context, pane PaneRef) (bool, error)
}

// ErrCannotTell: the host has no say in what runs in a pane (herdr-core), or cannot close one.
var ErrCannotTell = errors.New("this engine cannot close it from here")

// ShellAtRest is nil when a terminal an Agent left holds only its shell, and else why it is not closed as finished.
func ShellAtRest(ctx context.Context, h Host, ref PaneRef) error {
	idle := false
	if _, ok := h.(Organizer); !ok {
		return ErrCannotTell
	}
	switch h := h.(type) {
	case RestingShell:
		rest, err := h.PaneShellAtRest(ctx, ref)
		idle = err == nil && rest
	case ForegroundNamer:
		names, err := h.PaneForeground(ctx, ref)
		idle = err == nil && len(names) > 0 && AllShells(names)
	default:
		return ErrCannotTell
	}
	if !idle {
		return errors.New("something runs in it") // the user is using it
	}
	return nil
}

// QuitThenClose is how an Agent's terminal is closed, whichever way that was asked: Ctrl+C (press) twice, then shut. Just
// ahead of each of them who says whose the pane is right then (touched: a key went before), and an error of it ends the
// close: a key goes only to the Agent being closed, shut also to the shell it left (live false). gone: the pane went
// meanwhile, which missing tells from an error of the host.
func QuitThenClose(who func(touched bool) (p Agent, live bool, err error), press func() error, shut func(p Agent) error, missing func(error) bool) (gone bool, err error) {
	touched := false
	for _, wait := range []time.Duration{200 * time.Millisecond, 500 * time.Millisecond} {
		_, live, err := who(touched)
		if err != nil {
			return missing(err), err
		}
		if !live {
			break
		}
		if err := press(); missing(err) {
			return true, err
		}
		touched = true
		time.Sleep(wait)
	}
	p, _, err := who(touched)
	if err == nil {
		err = shut(p)
	}
	return missing(err), err
}

// Reap closes the terminal a failed start opened: created, in space when the start made none of its own.
func Reap(ctx context.Context, org Organizer, created *Created, space string) error {
	if r, ok := org.(Reaper); ok {
		return r.Reap(ctx, created)
	}
	return org.Close(ctx, created.Pane, cmp.Or(created.SpaceID, space), created.SlotID)
}

// AllShells: every program in front of a pane is a shell.
func AllShells(names []string) bool {
	for _, name := range names {
		if !ShellProgram(name) {
			return false
		}
	}
	return true
}

// FrontProgram is the program a pane shows in front: the first that is not a shell, else its shell, without a login
// shell's leading "-" or a directory.
func FrontProgram(names []string) string {
	pick := ""
	for _, name := range names {
		if !ShellProgram(name) {
			pick = name
			break
		}
		if pick == "" {
			pick = name
		}
	}
	return filepath.Base(strings.TrimPrefix(pick, "-"))
}
