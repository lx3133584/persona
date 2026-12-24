package runsettings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
)

// confirmWait is how long a run waits for the hub to say whose device a pick came from; then it goes without the pick.
const confirmWait = 2 * time.Second

// Picks reads the modes the owner picked in the conversations tasks run in.
//
// The record of a mode change names the credential it was made with, and one minted for something else leaves the same
// record as the owner's browser. Only the hub can tell them apart, so a change counts as the owner's pick once the hub
// says its credential is one of their own devices. What is not confirmed, for whatever reason, is not followed. The zero
// value has nobody to ask and follows nothing.
type Picks struct {
	devices ownerDevices
	own     sync.Map // the credentials the hub confirmed: what one is for never changes
}

// ownerDevices asks the hub whether a credential is one of the owner's own devices.
type ownerDevices interface {
	OwnerDevice(ctx context.Context, credential string) (bool, error)
}

// Ask sets who asks the hub whose a credential is: devices, when it can.
func (p *Picks) Ask(devices any) { p.devices, _ = devices.(ownerDevices) }

// In is the mode the owner last picked in a conversation, wherever it went on since; "" when they picked none. passed
// says why the latest change there is not followed, "" when nothing was passed over.
func (p *Picks) In(ctx context.Context, store any, machine, session string) (mode, passed string, err error) {
	st, ok := store.(interface {
		SessionModeChanges(ctx context.Context, machine, session string, limit int) ([]db.SessionModeChange, error)
	})
	if !ok || session == "" {
		return "", "", nil
	}
	// A conversation that moved to another launcher or computer went on under the ids of its segments.
	parts := []logwire.Segment{{MachineID: machine, SessionID: session}}
	if l, ok := store.(interface {
		LogicalConversation(ctx context.Context, machine, session string) (*db.LogicalConversation, error)
	}); ok {
		if moved, err := l.LogicalConversation(ctx, machine, session); err != nil {
			return "", "", err
		} else if moved != nil && len(moved.Segments) > 0 {
			parts = moved.Segments
		}
	}
	var changes []db.SessionModeChange
	for _, s := range parts {
		rows, err := st.SessionModeChanges(ctx, s.MachineID, s.SessionID, 200)
		if err != nil {
			return "", "", err
		}
		changes = append(changes, rows...)
	}
	ctx, cancel := context.WithTimeout(ctx, confirmWait)
	defer cancel()
	asked := map[string]error{}
	mode, passed = picked(changes, func(credential string) error {
		err, known := asked[credential]
		if !known {
			err = p.confirm(ctx, credential)
			asked[credential] = err
		}
		return err
	})
	return mode, passed, nil
}

// confirm says why credential does not count as one of the owner's own devices; nil when it is one.
func (p *Picks) confirm(ctx context.Context, credential string) error {
	if _, ok := p.own.Load(credential); ok {
		return nil
	}
	if p.devices == nil {
		return errors.New("there is no hub to ask whose device it was made on")
	}
	type answer struct {
		own bool
		err error
	}
	said := make(chan answer, 1) // a call that ignores ctx holds no run back
	go func() {
		own, err := p.devices.OwnerDevice(ctx, credential)
		said <- answer{own, err}
	}()
	select {
	case <-ctx.Done():
		return errors.New("the hub did not say in time whose device it was made on")
	case a := <-said:
		if a.err != nil {
			return fmt.Errorf("the hub could not say whose device it was made on: %w", a.err)
		}
		if !a.own {
			return errors.New("the hub does not know it as one of the owner's own devices")
		}
	}
	p.own.Store(credential, true)
	return nil
}

// picked is the mode the owner last chose in a conversation, by its recorded changes in any order; "" when they chose
// none. confirm says why a credential is not one of their own devices. A pick that waited for a restart and never got it
// leaves the one before it.
func picked(changes []db.SessionModeChange, confirm func(credential string) error) (mode, passed string) {
	changes = slices.Clone(changes)
	slices.SortStableFunc(changes, func(a, b db.SessionModeChange) int { return a.At.Compare(b.At) })
	before, waiting := "", false
	for _, c := range changes {
		switch c.Kind {
		case db.ModeChangeSet:
			if err := notPicked(c, confirm); err != nil {
				passed = fmt.Sprintf("the change to %s at %s: %v", c.To, c.At.UTC().Format(time.RFC3339), err)
				continue // a pick before it may still wait for its restart
			}
			if !waiting {
				before = mode
			}
			mode, passed, waiting = c.To, "", c.Applied == db.ModeAppliedRestart
		case db.ModeChangeRestartDone:
			waiting = false
		case db.ModeChangeRestartDropped, db.ModeChangeRestartFailed:
			if waiting && c.To == mode {
				mode, waiting = before, false
			}
		}
	}
	return mode, passed
}

// notPicked says why c cannot be told to be the owner's own choice in the conversation's permission menu; nil when it is.
func notPicked(c db.SessionModeChange, confirm func(credential string) error) error {
	switch {
	case c.ActorKind != "device" || c.DeviceID == "":
		return fmt.Errorf("it was made by %q, not on one of the owner's devices", c.ActorKind)
	case c.Applied == "":
		return errors.New("it does not say it was made in the permission menu: an approved plan made it, or an older computer recorded it")
	}
	return confirm(c.DeviceID)
}
