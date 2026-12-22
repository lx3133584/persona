package prompts

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// The digest carries each task's acceptance criteria and newest evidence, so a wake needs no task_get to judge it.
// Both come from Agents and grow without bound, so everything here is flattened to one line, escaped, and then cut to
// these limits, in characters. A budget counts lines as the letter has them, with heading, indent and line end. The task
// ledger keeps the full text.
//
// The criteria and the evidence are two parts of the letter that do not know of each other: within a part, lines that
// are the same are one line, and nothing else is taken for a repeat.
const (
	superviseCriteriaMax    = 6    // criteria listed for a task; the rest are counted
	superviseCriterionRunes = 90   // one criterion
	superviseProofRunes     = 136  // the evidence on one criterion: what an evidence line has beside `criterion 12 [not_met]: `
	superviseCriteriaBudget = 1000 // a task's criteria with their evidence and counts
	superviseEvidenceMax    = 4    // evidence lines for a task
	superviseEvidenceRunes  = 160  // one of them, without its indent
	superviseEvidenceBudget = 500  // all of them, with the count of those left out
	superviseBriefBudget    = 4000 // every task of the digest
	superviseCriterionFloor = 16   // a shorter cut says nothing: the task shows its counts, or a line drops its evidence
	superviseProofPrefix    = 28   // ` — supervisor 12-22 03:04Z: `
)

// What assistant/supervise.md puts around the lines.
var (
	superviseCriteriaHead = utf8.RuneCountInString("   验收标准：\n")
	superviseCriteriaNone = superviseCriteriaHead + utf8.RuneCountInString("未记录")
	superviseCriteriaLine = utf8.RuneCountInString("   \n")
	superviseEvidenceHead = utf8.RuneCountInString("   它给的证据：\n")
	superviseEvidenceLine = utf8.RuneCountInString("   - \n")
)

// SuperviseCriterion is one done_when entry with its latest report or check.
type SuperviseCriterion struct {
	Text, State, Evidence string // State: pending, met, not_met; empty when unknown
	By                    string // who set State (agent:<machine>/<session>, supervisor:<conversation>, judge)
	At                    time.Time
}

// NewSuperviseCriterion is a criterion of the task ledger; at is nil until it is reported or checked.
func NewSuperviseCriterion(text, state, evidence, by string, at *time.Time) SuperviseCriterion {
	c := SuperviseCriterion{Text: text, State: state, Evidence: evidence, By: by}
	if at != nil {
		c.At = *at
	}
	return c
}

// CriterionNews is every reported or checked criterion in full, one line each. The durable fingerprint of a signal
// reads these lines, so a change here tells every open signal again.
func CriterionNews(criteria []SuperviseCriterion) []string {
	var news []string
	for i, c := range criteria {
		if !c.At.IsZero() {
			news = append(news, fmt.Sprintf("criterion %d [%s] %s — %s (%s at %s)", i+1, c.State, c.Text, c.Evidence, c.By, c.At.UTC().Format(time.RFC3339)))
		}
	}
	return news
}

// superviseView is an entry as the digest shows it: Evidence is the cut list, Brief the task's criteria on its first
// signal.
type superviseView struct {
	SuperviseEntry
	Evidence []string
	Brief    *superviseBrief
	Bare     bool // in place of Brief where the letter has no line for it: nothing to tell and nothing that needs it, or no room
}

// superviseBrief without Counts tells that a task has no criteria.
type superviseBrief struct {
	Counts string
	Lines  []string
	More   int
}

// evidenceLine may be listed as a task's evidence: a line its Agent reported, or the evidence on a criterion.
type evidenceLine struct {
	item, entry int
	label, text string // label names the criterion; text is the full line
	pressing    bool   // about a blocker, a failure, a question or an unmet criterion
	at          time.Time
}

// superviseViews cuts every task's criteria and evidence to the digest's limits; clipped tells that something of them
// was left out. Signals of one task that are not grouped are separate items here and share its allowance.
func superviseViews(tasks [][]SuperviseEntry) (views [][]superviseView, clipped bool) {
	items := map[string][]int{} // a task's items
	for i, task := range tasks {
		view := make([]superviseView, len(task))
		for j, e := range task {
			view[j].SuperviseEntry = e
		}
		views = append(views, view)
		key := cmp.Or(task[0].ID, strconv.Itoa(i))
		items[key] = append(items[key], i)
	}
	budget := superviseBriefBudget
	for key, of := range items { // a task with neither takes nothing of the budget but the lines that hold up its sessions
		if !slices.ContainsFunc(of, func(i int) bool {
			return len(taskCriteria(tasks[i])) > 0 || slices.ContainsFunc(tasks[i], func(e SuperviseEntry) bool { return len(e.Evidence) > 0 })
		}) {
			lines := 0
			for _, i := range of {
				lines += superviseCriteriaNone * btoi(needsCriteriaLine(tasks[i]))
			}
			lines = min(lines, budget)
			briefTask(tasks, views, of, lines)
			budget -= lines
			delete(items, key)
		}
	}
	share := budget / max(len(items), 1)
	for _, of := range items {
		if briefTask(tasks, views, of, share) {
			clipped = true
		}
	}
	return views, clipped
}

// briefTask sets the criteria and the evidence that one task's items show, within share.
func briefTask(tasks [][]SuperviseEntry, views [][]superviseView, items []int, share int) (clipped bool) {
	var criteria []SuperviseCriterion
	at := -1 // the item that has them
	for _, i := range items {
		if found := taskCriteria(tasks[i]); len(found) > 0 {
			criteria, at = found, i
			break
		} else if at < 0 && tellsCriteria(tasks[i]) {
			at = i
		}
	}
	lines := taskEvidence(tasks, items, criteria, at)
	if len(criteria) > 0 {
		own := superviseCriteriaBudget
		for _, i := range items {
			other := &superviseBrief{Counts: "见同一任务的另一条"}
			if n := other.runes(); i != at && needsCriteriaLine(tasks[i]) && share-n >= superviseCriteriaNone {
				views[i][0].Brief = other
				own, share = own-n, share-n
			}
		}
		views[at][0].Brief, clipped = briefCriteria(criteria, min(own, share-min(superviseEvidenceBudget, share/3)), share)
		share -= views[at][0].Brief.runes()
	} else {
		for _, i := range items {
			if (i == at && len(lines) > 0 || needsCriteriaLine(tasks[i])) && share >= superviseCriteriaNone {
				views[i][0].Brief = &superviseBrief{}
				share -= superviseCriteriaNone
			} else if i == at {
				views[i][0].Bare = true
			}
		}
	}
	// The limits hold for the task, so the lines a decision may rest on take their place first, then the newest.
	slices.SortStableFunc(lines, func(a, b evidenceLine) int {
		return cmp.Or(btoi(b.pressing)-btoi(a.pressing), b.at.Compare(a.at))
	})
	seen := map[string]bool{}
	lines = slices.DeleteFunc(lines, func(l evidenceLine) bool { // by the full line: what a cut leaves of two can look the same
		again := seen[l.label+l.text]
		seen[l.label+l.text] = true
		return again
	})
	budget := min(superviseEvidenceBudget, share)
	left, more := superviseEvidenceMax, 0
	var moreIn *superviseView
	count := func(n int) string { return fmt.Sprintf("+%d more", n) }
	around := func(view *superviseView) int { // what the letter puts around another line of the signal
		if len(view.Evidence) == 0 {
			return superviseEvidenceHead + superviseEvidenceLine
		}
		return superviseEvidenceLine
	}
	for i, l := range lines {
		view := &views[l.item][l.entry]
		room := budget - around(view)
		if more > 0 || i < len(lines)-1 {
			room -= superviseEvidenceHead + superviseEvidenceLine + utf8.RuneCountInString(count(len(lines)))
		}
		room = min(superviseEvidenceRunes, room)
		if left == 0 || room < min(superviseCriterionFloor, utf8.RuneCountInString(l.text)) {
			if more++; moreIn == nil {
				moreIn = view
			}
			continue
		}
		line, whole := l.within(room)
		clipped = clipped || !whole
		budget -= around(view) + utf8.RuneCountInString(line)
		view.Evidence = append(view.Evidence, line)
		left--
	}
	if n := count(more); more > 0 {
		if clipped = true; around(moreIn)+utf8.RuneCountInString(n) <= budget {
			moreIn.Evidence = append(moreIn.Evidence, n)
		}
	}
	return clipped
}

// taskEvidence is what may be listed as a task's evidence. The apps' cards show a person the evidence and not the
// criteria, so what an unmet criterion rests on and the links of the others are here too.
func taskEvidence(tasks [][]SuperviseEntry, items []int, criteria []SuperviseCriterion, criteriaAt int) (lines []evidenceLine) {
	add := func(l evidenceLine) {
		if l.text = ContextBody(flatten(l.text)); l.text != "" {
			lines = append(lines, l)
		}
	}
	for _, i := range items {
		for j, e := range tasks[i] {
			sources := e.Joined // each report's evidence weighs what that report did
			if len(sources) == 0 {
				sources = []SuperviseEntry{e}
			}
			for _, source := range sources {
				for k, text := range source.Evidence {
					at := source.EvidenceAt
					if len(source.EvidenceTimes) == len(source.Evidence) {
						at = source.EvidenceTimes[k]
					}
					add(evidenceLine{item: i, entry: j, text: text, pressing: pressing(source), at: at})
				}
			}
		}
	}
	for k, c := range criteria {
		if unmet := c.State == "not_met"; !c.At.IsZero() && (unmet || len(links(flatten(c.Evidence))) > 0) {
			add(evidenceLine{item: criteriaAt, label: fmt.Sprintf("criterion %d [%s]: ", k+1, c.State), text: c.Evidence, pressing: unmet, at: c.At})
		}
	}
	return lines
}

// within is the line cut to room, and whether that shows all of the text. The label goes where it would cost the end of a
// text that fits without it, or a link.
func (l evidenceLine) within(room int) (line string, whole bool) {
	bare := clipProof(l.text, room)
	if n := room - utf8.RuneCountInString(l.label); l.label != "" && n >= superviseCriterionFloor {
		if cut := clipProof(l.text, n); cut == l.text || bare != l.text && hasLinks(cut, links(bare)) {
			return l.label + cut, cut == l.text
		}
	}
	return bare, bare == l.text
}

// pressing: the signal is a blocker, a failure or a question.
func pressing(e SuperviseEntry) bool {
	for _, kind := range []string{e.Kind, e.Report, e.Reported} {
		switch kind {
		case "blocked", "question", "failed", "interrupted", "timed_out", "stuck", "needs_you", "ask":
			return true
		}
	}
	return false
}

// tellsCriteria: a lone batch of agent_send replies is about the messages, not the task's acceptance.
func tellsCriteria(task []SuperviseEntry) bool {
	return task[0].ID != "" && (len(task) > 1 || task[0].Kind != "agent_send_replies")
}

// needsCriteriaLine: the apps read the computer and the session at the end of a lone signal's reason, which for them goes
// on to the next heading they know. They do not know the one of the automatic delivery evidence. Where that would come
// right behind the reason, the criteria keep their line in between, whatever it says, or no app could open the session.
func needsCriteriaLine(task []SuperviseEntry) bool {
	e := task[0]
	return len(task) == 1 && e.DeliveryEvidence != "" && e.Machine+e.Session != "" &&
		e.Asked+e.Started+e.Said+e.Last == "" && e.Closeout == nil && e.Review == nil // the usual headings before it, all known
}

// taskCriteria is what the digest lists as a task's criteria: with their states, or their text alone where nothing
// tracks them.
func taskCriteria(task []SuperviseEntry) []SuperviseCriterion {
	e := task[0]
	if !tellsCriteria(task) {
		return nil
	}
	if len(e.Criteria) > 0 {
		return e.Criteria
	}
	out := make([]SuperviseCriterion, 0, len(e.DoneWhen))
	for _, text := range e.DoneWhen {
		out = append(out, SuperviseCriterion{Text: text})
	}
	return out
}

// briefCriteria counts a task's criteria and lists them within budget. When they do not all fit, the unmet ones come
// first; each keeps its done_when number, which task_review's checks take. The states alone may take all of the task's share.
func briefCriteria(criteria []SuperviseCriterion, budget, share int) (brief *superviseBrief, clipped bool) {
	counts := map[string]int{}
	order := make([]int, len(criteria))
	for i, c := range criteria {
		counts[c.State]++
		order[i] = i
	}
	brief = &superviseBrief{}
	var parts []string
	for _, state := range []string{"met", "not_met", "pending"} {
		if n := counts[state]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, state))
		}
	}
	if n := counts[""]; n > 0 {
		parts = append(parts, strconv.Itoa(n))
	}
	if brief.Counts = strings.Join(parts, ", "); brief.runes() > share {
		brief.Counts = strconv.Itoa(len(criteria))
	}
	if len(order) > superviseCriteriaMax {
		slices.SortStableFunc(order, func(a, b int) int {
			return cmp.Compare(btoi(criteria[a].State != "not_met"), btoi(criteria[b].State != "not_met"))
		})
		order = order[:superviseCriteriaMax]
		slices.Sort(order)
		brief.More = len(criteria) - len(order)
	}
	room := budget - brief.runes()
	brief.Lines = make([]string, len(order))
	proofs := 0
	for k, i := range order {
		brief.Lines[k] = strconv.Itoa(i+1) + ". "
		if state := criteria[i].State; state != "" {
			brief.Lines[k] += "[" + state + "] "
		}
		room -= superviseCriteriaLine + utf8.RuneCountInString(brief.Lines[k])
		if !criteria[i].At.IsZero() {
			proofs++
		}
	}
	textCap := min(superviseCriterionRunes, room/len(order))
	if textCap < superviseCriterionFloor {
		if brief.Lines, brief.More = nil, len(criteria); brief.runes() > budget {
			brief.More = 0
		}
		return brief, true
	}
	for k, i := range order {
		text := clipLine(criteria[i].Text, textCap)
		clipped = clipped || text != ContextBody(flatten(criteria[i].Text))
		brief.Lines[k] += text
		room -= utf8.RuneCountInString(text)
	}
	proofCap := superviseProofRunes
	if proofs > 0 {
		proofCap = min(proofCap, room/proofs-superviseProofPrefix)
	}
	for k, i := range order {
		c := criteria[i]
		if c.At.IsZero() {
			continue
		}
		if proofCap < superviseCriterionFloor {
			clipped = true
			continue
		}
		who, _, _ := strings.Cut(c.By, ":")
		brief.Lines[k] += " — " + clipLine(who, 10) + " " + c.At.UTC().Format("01-02 15:04Z")
		if full := ContextBody(flatten(c.Evidence)); full != "" {
			proof := clipProof(full, proofCap)
			clipped = clipped || proof != full
			brief.Lines[k] += ": " + proof
		}
	}
	return brief, clipped || brief.More > 0
}

// runes is what the criteria take in the letter.
func (b *superviseBrief) runes() int {
	n := superviseCriteriaHead + utf8.RuneCountInString(b.Counts)
	for _, line := range b.Lines {
		n += superviseCriteriaLine + utf8.RuneCountInString(line)
	}
	if b.More > 0 {
		n += superviseCriteriaLine + utf8.RuneCountInString(fmt.Sprintf("+%d more", b.More))
	}
	return n
}

func flatten(s string) string { return strings.Join(strings.Fields(s), " ") }

// clipLine is s on one line, at most n characters, unable to open or close a context block.
func clipLine(s string, n int) string { return clipAtLink(ContextBody(flatten(s)), n) }

// clipAtLink is clipRunes of an escaped line that leaves a link out rather than cut it: what is left of one is another
// address. Where hardly a word is before it, its host and path show without what the apps know a link by (https://, www.).
// Known limit: an address without a scheme (www.example.com/…) is cut like any word.
// A cut can also end a longer word where a tag's name ends, hence the second look.
func clipAtLink(line string, n int) string {
	cut := clipRunes(line, n)
	if cut == line {
		return line
	}
	at := len(cut) - len("…")
	for _, link := range superviseLink.FindAllStringIndex(line, -1) {
		if from := link[0]; from < at && at < from+len(trimLink(line[from:link[1]])) {
			if before := strings.TrimRight(line[:from], " "); utf8.RuneCountInString(before) >= superviseCriterionFloor {
				return before + "…"
			}
			_, address, _ := strings.Cut(line[from:], "://")
			return clipAtLink(line[:from]+strings.TrimPrefix(address, "www."), n)
		}
	}
	return clipRunes(ContextBody(cut), n)
}

// superviseLink and trimLink find a link where the apps' cards do (trimURL in web/src/ui/markdown-syntax.ts).
var superviseLink = lazyre.New("https?://[!#-;=?-_a-~]+")

func trimLink(link string) string {
	link = strings.TrimRight(link, `.,;:!?'"*_~`)
	for _, pair := range []string{"()", "[]"} {
		for strings.HasSuffix(link, pair[1:]) && strings.Count(link, pair[:1]) < strings.Count(link, pair[1:]) {
			link = strings.TrimRight(link[:len(link)-1], ".,;:!?")
		}
	}
	return link
}

// hasLink: a cut or longer link is not this one.
func hasLink(text, link string) bool { return slices.Contains(links(text), link) }

func hasLinks(text string, want []string) bool {
	return !slices.ContainsFunc(want, func(link string) bool { return !hasLink(text, link) })
}

func links(line string) []string {
	found := superviseLink.FindAllString(line, -1)
	for i, link := range found {
		found[i] = trimLink(link)
	}
	return found
}

// clipProof is clipLine of an escaped line that keeps the links a cut would drop, after the cut and in their order. The
// first links go first: a later one is left out where it would cost an earlier one.
func clipProof(line string, n int) string {
	end := ""
	var kept []string
	for _, link := range links(line) {
		if with, fits := linksAtEnd(line, append(slices.Clip(kept), link), n); fits && !slices.Contains(kept, link) {
			kept, end = append(kept, link), with
		}
	}
	return clipAtLink(line, n-utf8.RuneCountInString(end)) + end
}

// linksAtEnd is what follows the cut line so that all of want, links in their order in it, show within n characters:
// the last ones, as few as will do.
func linksAtEnd(line string, want []string, n int) (end string, fits bool) {
	for inLine := len(want); inLine >= 0; inLine-- {
		if inLine < len(want) {
			end = " " + want[inLine] + end
		}
		room := n - utf8.RuneCountInString(end)
		if end != "" && room < superviseCriterionFloor {
			return "", false
		}
		if hasLinks(clipAtLink(line, room), want[:inLine]) {
			return end, true
		}
	}
	return "", false
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
