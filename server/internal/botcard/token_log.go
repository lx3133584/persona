package botcard

import (
	"errors"
	"fmt"
	"net/url"
	"time"
)

// tokenQuiet is how long failures to get a token are not logged again while none is had.
const tokenQuiet = 10 * time.Minute

// TokenLog says in the log how each exchange for a client's tenant token went: which app, how long it took and, of one
// that failed, the HTTP status and whether the answer had a body, never what was in it. Of failures in a row it logs the
// first and then one every tokenQuiet. A token from the cache is no exchange. One exchange runs at a time.
type TokenLog struct {
	logf          func(string, ...any) // nil logs nothing
	failed        int                  // in a row
	since, saidAt time.Time            // the first of them, and the last line about them
}

// NewTokenLog is one that says it to logf.
func NewTokenLog(logf func(string, ...any)) TokenLog { return TokenLog{logf: logf} }

// Note takes one exchange that ended: status is 0 when no answer came, or a token source was asked instead of Feishu.
func (l *TokenLog) Note(app string, took time.Duration, status int, empty bool, err error) {
	if l.logf == nil {
		return
	}
	now, took := time.Now(), took.Round(time.Millisecond)
	if err == nil {
		after := ""
		if l.failed > 0 {
			after = fmt.Sprintf(", after %d failures since %s", l.failed, l.since.Format(time.DateTime))
		}
		l.logf("feishu bot: got an access token for app %s in %v%s", app, took, after)
		l.failed = 0
		return
	}
	if l.failed++; l.failed == 1 {
		l.since = now
	} else if now.Sub(l.saidAt) < tokenQuiet {
		return
	}
	l.saidAt = now
	how := "the token source gave none" // in words of its own, which may say anything
	var api *APIError
	var link *url.Error
	switch {
	case status != 0 && empty:
		how = fmt.Sprintf("HTTP %d, empty body", status)
	case status != 0 && errors.As(err, &api):
		how = fmt.Sprintf("HTTP %d, body not empty, code %d", status, api.Code)
	case status != 0:
		how = fmt.Sprintf("HTTP %d, body not empty, not an answer of Feishu's", status)
	case errors.As(err, &link):
		how = fmt.Sprintf("no answer (%v)", link.Err)
	}
	l.logf("feishu bot: no access token for app %s: %s, in %v; failure %d in a row since %s", app, how, took, l.failed, l.since.Format(time.DateTime))
}
