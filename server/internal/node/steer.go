package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/steerrest"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/screen"
)

// steerBlocked covers local asks that have not reached the hub yet, and the
// manager's pending cards that a runtime's working row may not show.
func (n *Node) steerBlocked(id string) bool {
	if n.hasPendingInteraction(id) || n.waitsForInput(id) || n.unrecordedSwitch(id) != nil {
		return true
	}
	if n.state != nil {
		st, _ := n.state.get(id)
		if st.PendingSwitch != nil || st.Compaction.Running() {
			return true
		}
	}
	return n.runtimes != nil && n.runtimes.compacting(id)
}

// One interrupt, then wait for positive evidence of settlement. Only the
// caller sends the message, through its ordinary send and receipt path.
func interruptForSteer(ctx context.Context, interrupt func(context.Context) (bool, error), settled func(context.Context) bool) error {
	ok, err := steerrest.WaitInterrupt(ctx, interrupt, settled)
	if err != nil {
		return refusal("steer_interrupt_failed", i18n.T(i18n.From(ctx), "rpc-errors.steer_interrupt_failed"), nil)
	}
	if !ok {
		return refusal("steer_timeout", i18n.T(i18n.From(ctx), "rpc-errors.steer_timeout"), nil)
	}
	return nil
}

// steerRuntime returns whether the send should carry native steer. A runtime
// with no native steer must acknowledge an interrupt or publish a settled row.
func (n *Node) steerRuntime(ctx context.Context, h *runtimeConn, id string, assistant bool) (bool, error) {
	row, _ := h.row(id)
	if row.BlocksSteer() || n.steerBlocked(id) {
		return false, nil
	}
	agy := h.agent() == agyAgent
	if row.Status != proto.StatusWorking {
		// The Assistant companion owns the active prompt. Its row may still
		// describe the previous reply when it receives the follow-up.
		return assistant && agy, nil
	}
	h.mu.Lock()
	caps := h.hello.Caps
	h.mu.Unlock()
	if agy || caps.Steer {
		return true, nil
	}
	if !caps.Interrupt {
		return false, refusal("steer_interrupt_failed", i18n.T(i18n.From(ctx), "rpc-errors.steer_interrupt_failed"), nil)
	}
	return false, interruptForSteer(ctx, func(ctx context.Context) (bool, error) {
		return n.interruptRuntimeTurn(ctx, h, id, false)
	}, func(context.Context) bool {
		current, ok := h.row(id)
		return ok && steerrest.AtRest(current.Status)
	})
}

// turnUnanswered: Claude has the newest message and has not begun to answer it. Escape would make Claude take that
// message back into its input box and rest (withdrawn.go), so another one is typed without it: Claude queues it.
func (n *Node) turnUnanswered(id string) bool {
	f, err := n.file(id)
	if err != nil || n.refresh(id, f) != nil {
		return false
	}
	_, _, _, open := f.Unanswered()
	return open
}

// What a send's interrupt did to a working agent, as what a failed send says of it; "" when none went in.
const (
	interruptTried = "rpc-errors.steer_interrupt_tried" // the agent was not seen to rest after it
	interruptSeen  = "rpc-errors.steer_left_stopped"
)

// steerPane runs under the send's input lock. Escape may put the old
// prompt back into Claude's input box, so check it again before sending.
func (n *Node) steerPane(ctx context.Context, id, pane, kind string) (how string, err error) {
	a, live := n.agent(id)
	if !live || a.AgentStatus != proto.StatusWorking || n.steerBlocked(id) || n.pluginCompactionLive(id, time.Now()) != nil {
		return "", nil
	}
	if kind == "claude" && n.turnUnanswered(id) {
		return "", nil
	}
	if kind == agyAgent || kind == cursorAgent {
		// These pane routes normally rely on the host's prompt check.
		// Check before pressing Escape as well.
		if err := n.checkPaneFor(ctx, pane, kind, sendOpts{readBox: true}); err != nil {
			return "", err
		}
	}
	err = interruptForSteer(ctx, func(ctx context.Context) (bool, error) {
		return false, n.sendKeys(ctx, pane, "esc")
	}, func(ctx context.Context) bool {
		cur, err := n.paneAgent(ctx, pane)
		if err != nil || cur == nil {
			return false
		}
		if p := n.transcriptPath(id); kind == "claude" && p != "" {
			// The interrupt line, not a read from before it: that one is kept as long as this waits.
			if st, err := os.Stat(p); err == nil {
				n.metaNow(p, st)
			}
		}
		return steerrest.AtRest(n.liveStatus(id, *cur, time.Now()))
	})
	how = interruptSeen
	if err != nil {
		if how = interruptTried; kind != "claude" || rpcCode(err) != "steer_timeout" {
			return "", err
		}
	}
	unsettled := err // then Claude takes the message only into a box that is there and empty: as a turn, or into its queue
	if err := n.checkPaneFor(ctx, pane, kind, sendOpts{readBox: true, lookOnly: unsettled != nil}); err != nil || unsettled == nil {
		return how, err // a message Claude took back is a draft like any other: it stays, for the person to decide
	}
	s, err := n.readPaneANSI(ctx, pane, "visible", 60)
	code, in := screen.CheckClaude(s)
	work, _ := parseClaudeStatus(s)
	if err != nil || code != "" || !in.Box || strings.HasPrefix(work.Verb, "Compacting") || n.steerBlocked(id) || n.pluginCompactionLive(id, time.Now()) != nil {
		return how, unsettled
	}
	return how, nil
}

// noteInterrupt adds to a failed send what its interrupt did to the agent: nobody else will say so, and it may wait
// for a message that did not come. steer_timeout says it itself.
func noteInterrupt(ctx context.Context, how string, err error) error {
	if err == nil || how == "" || rpcCode(err) == "steer_timeout" {
		return err
	}
	note := i18n.T(i18n.From(ctx), how)
	var re *rpc.Error
	if !errors.As(err, &re) {
		return fmt.Errorf("%w %s", err, note)
	}
	said := *re
	said.Message += note
	return &said
}

func (n *Node) steerOutside(ctx context.Context, id string) (how string, err error) {
	c, ok := n.outsideClaude(id)
	if !ok || c.Status != "busy" || n.steerBlocked(id) || n.turnUnanswered(id) {
		return "", nil
	}
	err = interruptForSteer(ctx, func(ctx context.Context) (bool, error) {
		if pane := outsidePane(c); pane != "" {
			if err := n.checkPaneFor(ctx, pane, "claude", sendOpts{readBox: true}); err != nil {
				return false, err
			}
			return false, n.sendKeys(ctx, pane, "esc")
		}
		_, err := n.interruptOutside(ctx, id)
		return false, err
	}, func(context.Context) bool {
		cur, ok := n.outsideClaude(id)
		return ok && claudeBgStatus[cur.Status] == proto.StatusIdle
	})
	if err != nil {
		return "", err
	}
	return interruptSeen, nil
}
