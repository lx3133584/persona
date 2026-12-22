package transcript

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
)

// A turn that ended on a safety refusal (Meta.RefusalStop). Claude Code writes up to two records of one: its own
// system/model_refusal_no_fallback line, and the reply that stopped (stop_reason "refusal", or stop_details of type
// "refusal"; often its own <synthetic> one). Either alone is the stop and both, in either order, are one stop: it goes
// by the turn, not by the record. What comes after decides whether the turn is still stopped: a new turn, a reply from
// a model, the runtime's switch to a fallback, the user's interrupt or a different failure ends it. Words alone never
// make one, nor does a model_refusal_* subtype not known.
//
// This file is the one place that says it. Whoever needs to know (the node's recovery, a session's row, the line the
// conversation shows, the notification) reads it from a Meta that knows the whole turn: a reader that begins inside a
// turn takes what it has not read from RefusalTurnAt.

// RefusalTurn is the turn a transcript stands in, as its refusal needs it. The zero value is a turn not read yet: a
// record is then taken for the turn's own, since a refusal missed would be sent again.
type RefusalTurn struct {
	refusalStop *proto.RefusalStop // the safety refusal it ended on (RefusalStop)

	turnLine    string               // the line it began with, which names the turn and its stop; "" while it is not read
	turnCommand string               // a local command typed since: a turn of its own once the agent goes on from it
	turnLines   map[string]turnPlace // the turn's lines, by uuid

	metRefusal bool // a refusal was met in the turn, whether or not it stopped on it
	wentOn     int  // how many of its lines stood when it last went past one: what names only those tells of that one again

	refusalLine    proto.Item // the line shown for the turn's refusal, zero while there is none
	refusedMessage string     // the refused reply's message id: its other lines are not a newer reply
	lateRecord     bool       // the line being parsed is an earlier turn's record: what hangs from it is not this turn's
}

// turnPlace is where a line stands in its turn: the line the turn began with (turnLine or turnCommand) and how many of
// turnLines came before it.
type turnPlace struct {
	turn   string
	before int
}

// RefusalStop is the safety refusal the turn ended on, nil when it did not. Its Category is "" while no record named one:
// PublicRefusalStop is what a session says. Not to be modified in place.
func (t RefusalTurn) RefusalStop() *proto.RefusalStop { return t.refusalStop }

// Clone is t with a map of its own, for a reader that goes on from it.
func (t RefusalTurn) Clone() RefusalTurn {
	t.turnLines = maps.Clone(t.turnLines)
	return t
}

// RefusalTurnRead reports whether m has read the turn its refusal belongs to from its start.
func (m *Meta) RefusalTurnRead() bool { return m.turnLine != "" }

// PlaceInTurn puts a line of the main conversation into the turn: begins says it starts one.
func (m *Meta) PlaceInTurn(uuid, parent string, begins bool) {
	t := &m.RefusalTurn
	switch {
	case begins:
		m.clearRefusalStop()
		if m.RefusalTurn = (RefusalTurn{}); uuid != "" {
			m.turnLine = uuid
			m.place(uuid, uuid)
		}
	case t.lateRecord:
		t.lateRecord = false
	case t.turnLine != "" && uuid != "":
		t.place(uuid, cmp.Or(t.turnLines[parent].turn, t.turnLine))
	}
}

// place puts line uuid into the turn that began with line turn; one that has its place keeps it.
func (t *RefusalTurn) place(uuid, turn string) {
	if t.turnLines == nil {
		t.turnLines = map[string]turnPlace{}
	}
	at, ok := t.turnLines[uuid]
	if !ok {
		at.before = len(t.turnLines)
	}
	at.turn = turn
	t.turnLines[uuid] = at
}

// placeInTurn is PlaceInTurn for the line ParseLine just read into items.
func (m *Meta) placeInTurn(items []proto.Item) {
	if m.Codex || m.tree.sidechain && !m.Sidechain {
		return
	}
	for i := range items {
		it := &items[i]
		if !it.Wake && (it.Role != "user" || it.Queued || it.ToolUseID != "" || it.Kind != proto.KindText && it.Kind != proto.KindImage) {
			continue
		}
		if m.localInput && !it.Wake {
			if m.turnLine != "" && m.tree.uuid != "" {
				m.turnCommand = m.tree.uuid
				m.place(m.turnCommand, m.turnCommand)
			}
			return
		}
		m.PlaceInTurn(m.tree.uuid, m.tree.parent, true)
		return
	}
	m.PlaceInTurn(m.tree.uuid, m.tree.parent, false)
}

// ofThisTurn reports whether a refusal's record tells of how the turn stands: refused is the message it says was refused,
// parent the line it hangs from. The message decides whose record it is, and the parent only where none is named. A
// record of an earlier turn, or of a refusal the turn has gone past since, was written late: it stays in the transcript
// and stops nothing.
func (t *RefusalTurn) ofThisTurn(refused, parent string) bool {
	if name := cmp.Or(refused, parent); t.turnLine == "" || name == "" {
		return true
	} else if turn := t.turnLines[name].turn; turn == t.turnLine || turn != "" && turn == t.turnCommand {
		if last := max(t.turnLines[refused].before, t.turnLines[parent].before); last >= t.wentOn {
			if turn == t.turnCommand { // the agent went on from the command: that is the turn now
				t.turnLine, t.turnCommand, t.refusalLine, t.refusedMessage = turn, "", proto.Item{}, ""
			}
			return true
		}
	}
	t.lateRecord = true
	return false
}

// refusalReach is how much of a transcript turnsBack reads at first; it reads four times as much until that has the
// start it looks for.
const refusalReach = 1 << 20

// RefusalTurnAt is the turn a Claude transcript stands in at end, where a line ends, read back to the line it began with
// however far that is. gone are lines the user went back over (File.RewoundLines), which are no part of it.
func RefusalTurnAt(r io.ReaderAt, end int64, gone []string) RefusalTurn {
	turn, _, _ := turnsBack(r, end, gone, time.Time{})
	return turn
}

// RefusedSince reports whether the turn a Claude transcript stood in at at, or one after it, ended on a safety refusal
// before the turn it stands in at end, whenever its record was written; of that last turn a Meta says it. stood is false
// when it had no turn by then (zero: at all). end and gone are as RefusalTurnAt's.
func RefusedSince(r io.ReaderAt, end int64, gone []string, at time.Time) (refused, stood bool) {
	_, refused, stood = turnsBack(r, end, gone, at)
	return refused, stood
}

// turnsBack reads the lines before end from the start of the turn that stood at at (zero: the latest), and returns the
// turn they end in, whether one that ended from at on was refused, and whether one stood at at.
func turnsBack(r io.ReaderAt, end int64, gone []string, at time.Time) (last RefusalTurn, refused, stood bool) {
	left := setOf(gone)
	for reach := int64(refusalReach); ; reach *= 4 {
		start := max(end-reach, 0)
		m, in := Meta{}, bufio.NewReaderSize(io.NewSectionReader(r, start, end-start), 256<<10)
		whole := start == 0 // else the first line is cut
		for {
			line, err := in.ReadBytes('\n')
			if line = bytes.TrimSpace(line); whole && len(line) > 0 {
				before := m.RefusalTurn
				if ParseLine(0, line, &m); left[m.tree.uuid] {
					m.RefusalTurn = before
				} else if m.turnLine != before.turnLine {
					if at.IsZero() || !m.tree.ts.After(at) {
						stood, refused = true, false // the turns before this one are not asked about
					} else if before.refusalStop != nil {
						refused = true
					}
				}
				m.tree = treeLine{}
			}
			if whole = true; err != nil {
				break
			}
		}
		if stood || start == 0 {
			return m.RefusalTurn, refused, stood
		}
		refused = false // read again, from further back
	}
}

// refusalCategoryRe is what a category may look like to be passed on.
var refusalCategoryRe = lazyre.New(`^[A-Za-z0-9_.-]{1,64}$`)

// refusalCategory is a recorded category: "" when the record names none, proto.RefusalCategoryUnknown when what it names
// is not a plain identifier.
func refusalCategory(raw json.RawMessage) string {
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return proto.RefusalCategoryUnknown
	}
	if s == "" || refusalCategoryRe.MatchString(s) {
		return s
	}
	return proto.RefusalCategoryUnknown
}

// claudeRefusedReply reports whether an assistant line says its reply ended on a refusal, and the category it names.
func claudeRefusedReply(e *entry) (refused bool, category string) {
	var details struct {
		Type     json.RawMessage `json:"type"`
		Category json.RawMessage `json:"category"`
	}
	if len(e.Message.StopDetails) > 0 && json.Unmarshal(e.Message.StopDetails, &details) == nil && rawString(details.Type) == "refusal" {
		return true, refusalCategory(details.Category)
	}
	return e.Message.StopReason == "refusal", ""
}

// noteRefusalStop adds one record of a refusal to the turn's stop, or starts it, and returns the line that shows it: r is
// the record as it is shown, it the item for it, uuid its line.
func (m *Meta) noteRefusalStop(uuid, category string, it proto.Item, r proto.ModelRefusal) []proto.Item {
	name := cmp.Or(m.turnLine, uuid, it.TS.UTC().Format(time.RFC3339Nano)) // the record's own only while the turn has none
	stop := proto.RefusalStop{ID: proto.RefusalStopID(name), Category: category, At: it.TS}
	prev, shown := m.refusalStop, m.refusalLine
	if prev != nil && (m.turnLine == "" || prev.ID == stop.ID) {
		stop = *prev // copied, never changed in place: readers hold it
		switch {
		case stop.Category == "":
			stop.Category = category
		case category != "" && category != stop.Category:
			stop.Category = proto.RefusalCategoryUnknown
		}
	} else {
		prev = nil
	}
	m.refusalStop, m.RefusalStopObserved, m.metRefusal = &stop, true, true

	// One line for the turn, under one id whichever record came first. It goes out again, and takes the place of the one
	// already sent, when this record says more: a category, or the runtime's own words for a reply that had none.
	if shown.ID != "" {
		it.ID = shown.ID
		if was := *shown.ModelRefusal; prev != nil && (r.Subtype == proto.ModelRefusalStop || was.Subtype != proto.ModelRefusalStop) {
			r = was
		}
	}
	if r.Category = stop.Category; r.Category == proto.RefusalCategoryUnknown {
		r.Category = "" // the clients' words for a stop whose category cannot be told
	}
	it.ModelRefusal, it.Text = &r, refusalNoticeText(&r)
	if prev != nil && shown.ID != "" && shown.ModelRefusal.Category == r.Category && shown.ModelRefusal.Subtype == r.Subtype {
		return nil
	}
	m.refusalLine = it
	return []proto.Item{it}
}

func (m *Meta) clearRefusalStop() {
	m.refusalStop, m.RefusalStopObserved, m.refusedMessage = nil, true, ""
}

// wentPastRefusal is clearRefusalStop for a turn that shows it went on, or ended on something else: a record of that
// refusal still to come does not stop it again.
func (m *Meta) wentPastRefusal() {
	if m.metRefusal {
		m.wentOn = len(m.turnLines)
	}
	m.clearRefusalStop()
}

// refusedNotice notes the runtime's own record of a refusal it did not get past, and returns the line that shows it.
func (m *Meta) refusedNotice(line []byte, it proto.Item, r proto.ModelRefusal) []proto.Item {
	var fields struct {
		UUID     string          `json:"uuid"`
		Parent   string          `json:"parentUuid"`
		Refused  json.RawMessage `json:"refusedUserMessageUuid"`
		Category json.RawMessage `json:"apiRefusalCategory"`
	}
	_ = json.Unmarshal(line, &fields)
	if !m.ofThisTurn(rawString(fields.Refused), fields.Parent) {
		return nil
	}
	return m.noteRefusalStop(fields.UUID, refusalCategory(fields.Category), it, r)
}

// refusedReply notes a reply that ended on a refusal, and returns the line that shows it: the reply itself may have no
// words at all.
func (m *Meta) refusedReply(e *entry, category string, it proto.Item) []proto.Item {
	if !m.ofThisTurn("", e.ParentUUID) {
		return nil
	}
	shown := m.noteRefusalStop(e.UUID, category, it, proto.ModelRefusal{Subtype: proto.ModelRefusalStop})
	m.refusedMessage = e.Message.ID
	return shown
}

// withoutShownRefusals is items without the line shown for a turn's refusal where newer has it again: one is kept.
func withoutShownRefusals(items, newer []proto.Item) []proto.Item {
	for i := range newer {
		if !newer[i].ModelRefusal.Terminal() {
			continue
		}
		if at := slices.IndexFunc(items, func(it proto.Item) bool { return it.ID == newer[i].ID }); at >= 0 {
			items = slices.Delete(slices.Clone(items), at, at+1)
		}
	}
	return items
}

// replyAfterRefusal ends the turn's refusal for a line that shows the turn went past it: any other reply from a model,
// or the runtime's own reply for a different failure. A failure whose words still tell of a refusal, or that nothing
// structured tells apart, leaves the stop: a stop taken for an ordinary failure would be replayed.
func (m *Meta) replyAfterRefusal(e *entry) {
	if refused, _ := claudeRefusedReply(e); refused {
		return
	}
	if !e.IsAPIErrorMessage && e.Message.Model != "<synthetic>" {
		if m.refusalStop == nil || e.Message.ID == "" || e.Message.ID != m.refusedMessage {
			m.wentPastRefusal()
		}
		return
	}
	if m.refusalStop == nil || !e.IsAPIErrorMessage {
		return
	}
	var code string
	_ = json.Unmarshal(e.Error, &code)
	kind, _ := claudeErrorKind(code, e)
	switch status := e.APIErrorStatus; {
	case kind != "", code == "rate_limit", status >= http.StatusInternalServerError, status == http.StatusTooManyRequests,
		status == http.StatusUnauthorized, status == http.StatusForbidden, status == http.StatusNotFound:
	default:
		return
	}
	words := strings.ToLower(string(e.Message.Content))
	if assistantwire.SafetyRefusalText(words) {
		return
	}
	for _, w := range []string{"refus", "safeguard", "safety", "start a new session to continue"} {
		if strings.Contains(words, w) {
			return
		}
	}
	m.wentPastRefusal()
}

// PublicRefusalStop is stop as a session says it: a copy, its category never empty.
func PublicRefusalStop(stop *proto.RefusalStop) *proto.RefusalStop {
	if stop == nil {
		return nil
	}
	out := *stop
	if out.Category == "" {
		out.Category = proto.RefusalCategoryUnknown
	}
	return &out
}
