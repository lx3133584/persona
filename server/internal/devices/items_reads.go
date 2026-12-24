package devices

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Who keeps reading a computer's conversations. A read's own log line (calllog.go) names neither, so after an outage
// nobody could tell the web's reads from the history sync's. These are plain counters under one lock, and one line in
// the log per computer now and then: every itemsReadsTroubled while reads fail or are refused, every itemsReadsQuiet
// otherwise. The line is written by the read that finds it due, so a computer nobody reads logs nothing.
//
//	[m1] session.items reads in 1m0s: web sent=12 out=1 peak=3 unanswered=2 refused=40 longest=25s; sync sent=3 out=0 peak=1 longest=1.2s

const (
	itemsReadsTroubled = time.Minute
	itemsReadsQuiet    = 10 * time.Minute
)

// itemsReadSources is the order the line names them in.
var itemsReadSources = [...]devicewire.ReadSource{
	devicewire.ReadSourceWeb, devicewire.ReadSourcePhone, devicewire.ReadSourceSync, devicewire.ReadSourceOther,
}

// itemsReadCount is one source's reads of one computer since the last line.
type itemsReadCount struct {
	sent       int           // went to the computer
	out        int           // out now
	peak       int           // most out at once
	unanswered int           // sent, and the time ran out with no reply
	refused    int           // held back by the pause, not sent
	longest    time.Duration // the longest wait, of those still out too
}

// itemsReads is one computer's reads by source. The zero value is ready to use.
type itemsReads struct {
	mu    sync.Mutex
	since time.Time
	by    [len(itemsReadSources)]itemsReadCount
	out   [len(itemsReadSources)][]time.Time // when each read that is out now went out
}

func (r *itemsReads) sourceLocked(source devicewire.ReadSource, now time.Time) int {
	if r.since.IsZero() {
		r.since = now
	}
	if i := slices.Index(itemsReadSources[:], source); i >= 0 {
		return i
	}
	return len(itemsReadSources) - 1
}

// countLocked is a source's reads since the last line, with those still out as they are now.
func (r *itemsReads) countLocked(i int, now time.Time) itemsReadCount {
	c := r.by[i]
	c.out = len(r.out[i])
	for _, start := range r.out[i] {
		c.longest = max(c.longest, now.Sub(start))
	}
	return c
}

func (r *itemsReads) begin(source devicewire.ReadSource, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.sourceLocked(source, now)
	r.out[i] = append(r.out[i], now)
	r.by[i].sent++
	r.by[i].peak = max(r.by[i].peak, len(r.out[i]))
}

// end counts the read that began at start and ended with err, and is the line to log when one is due (flush: now).
func (r *itemsReads) end(source devicewire.ReadSource, err error, start, now time.Time, flush bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.sourceLocked(source, now)
	if at := slices.Index(r.out[i], start); at >= 0 {
		r.out[i] = slices.Delete(r.out[i], at, at+1)
	}
	c := &r.by[i]
	c.longest = max(c.longest, now.Sub(start))
	if _, silent := rpc.NoReply(err); silent {
		c.unanswered++
	} else if itemsUnsent(err) {
		c.sent = max(c.sent-1, 0) // begun before the last line, it may not be in this count
	}
	return r.lineLocked(now, flush)
}

// refused counts a read the pause held back, and is the line to log when one is due.
func (r *itemsReads) refused(source devicewire.ReadSource, now time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.by[r.sourceLocked(source, now)].refused++
	return r.lineLocked(now, false)
}

// lineLocked is the line for the time since the last one, "" when it is not due. It starts the next stretch: what is
// still out carries over.
func (r *itemsReads) lineLocked(now time.Time, flush bool) string {
	due := itemsReadsQuiet
	for _, c := range r.by {
		if c.unanswered > 0 || c.refused > 0 {
			due = itemsReadsTroubled
		}
	}
	took := now.Sub(r.since)
	if !flush && took < due {
		return ""
	}
	var parts []string
	for i := range r.by {
		c := r.countLocked(i, now)
		r.by[i] = itemsReadCount{peak: c.out}
		if c == (itemsReadCount{}) {
			continue
		}
		part := fmt.Sprintf("%s sent=%d out=%d peak=%d", itemsReadSources[i], c.sent, c.out, c.peak)
		if c.unanswered > 0 {
			part += fmt.Sprintf(" unanswered=%d", c.unanswered)
		}
		if c.refused > 0 {
			part += fmt.Sprintf(" refused=%d", c.refused)
		}
		parts = append(parts, part+fmt.Sprintf(" longest=%s", c.longest.Round(time.Millisecond)))
	}
	r.since = now
	return fmt.Sprintf("reads in %s: %s", took.Round(time.Second), strings.Join(parts, "; "))
}

func (m *Machine) logItemsReads(line string) {
	if line != "" {
		m.d.logf("[%s] session.items %s", m.cfg.ID, line)
	}
}
