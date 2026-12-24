package rpc

import (
	"sync"
	"time"
)

// TraceLog hands lines to a log that may be slow, so that whoever has one goes on at once. One goroutine writes them in
// order, only while there are any. At most traceLogKeep wait while as many are written; more are dropped and counted.
// The zero value is ready. Connections that follow one another share one: no more than that is ever left of them.
type TraceLog struct {
	mu      sync.Mutex
	waiting []traceLine
	dropped int
	writing bool
}

const traceLogKeep = 128

type traceLine struct {
	at     time.Time
	logf   func(format string, args ...any)
	format string
	args   []any
}

// To is logf by way of l. args are kept until they are written.
func (l *TraceLog) To(logf func(format string, args ...any)) func(format string, args ...any) {
	return func(format string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(l.waiting) >= traceLogKeep {
			l.dropped++
			return
		}
		l.waiting = append(l.waiting, traceLine{time.Now(), logf, format, args})
		if !l.writing {
			l.writing = true
			go l.write()
		}
	}
}

func (l *TraceLog) write() {
	for {
		l.mu.Lock()
		lines, dropped := l.waiting, l.dropped
		l.waiting, l.dropped, l.writing = nil, 0, len(lines) > 0
		l.mu.Unlock()
		if len(lines) == 0 {
			return
		}
		for _, line := range lines {
			if late := time.Since(line.at); late >= time.Second { // the log's own time is not when it happened
				line.format, line.args = line.format+" log_late=%s", append(line.args, seconds(late))
			}
			line.logf(line.format, line.args...)
		}
		if dropped > 0 {
			lines[0].logf("trace log: dropped=%d", dropped)
		}
	}
}
