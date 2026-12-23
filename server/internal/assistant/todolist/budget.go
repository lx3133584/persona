package todolist

import (
	"encoding/json"
	"slices"
	"time"
)

// The size of one unpaged list answer, its envelope included. Closed to-dos are history: they only ever add up.
const (
	// DetailBytes is what an answer may take with every row whole. Past it, the rows that closed first lose their detail.
	DetailBytes = 16 << 20
	// AnswerBytes is where the oldest closed rows are left out. The hub refuses a manager's answer over bus.MaxMessage
	// once it is unpacked, so an answer past this would not reach a client at all.
	AnswerBytes = 56 << 20
	// WholeSettled is how many of the settled rows stay whole whatever the answer's size: those that closed last.
	WholeSettled = PageLimitMax
)

// FitRows encodes n rows in the list's order. closed says when a settled row closed; a row that is not settled is always
// whole, and so are the keep settled ones that closed last, however old they are. The other settled rows, the latest
// closed first, are whole while the rows take at most detail bytes and in their compact form past it. When the rows still
// take more than limit bytes, those others are left out from the end of the list: last is then the index of the last one
// still there, where a client reads on from, and -1 while every row is there. The whole rows after last are in both.
func FitRows(n, keep, detail, limit int, closed func(int) (time.Time, bool), whole, compact func(int) any) (rows []json.RawMessage, last int, err error) {
	rows = make([]json.RawMessage, n)
	encode := func(i int, form func(int) any) json.RawMessage {
		var raw json.RawMessage
		if err == nil {
			raw, err = json.Marshal(form(i))
		}
		return raw
	}
	size := n // the commas between rows
	type settled struct {
		row int
		at  time.Time
	}
	var history []settled
	for i := range n {
		if at, ok := closed(i); ok {
			history = append(history, settled{i, at})
			continue
		}
		rows[i] = encode(i, whole)
		size += len(rows[i])
	}
	slices.SortStableFunc(history, func(a, b settled) int { return b.at.Compare(a.at) }) // equal times in the list's order
	open := size
	for next := 0; next < len(history) && size <= detail; next++ {
		i := history[next].row
		rows[i] = encode(i, whole)
		size += len(rows[i])
	}
	if err != nil || size <= detail {
		return rows, -1, err
	}

	short := make([]json.RawMessage, len(history))
	size = open
	for at, h := range history {
		short[at] = encode(h.row, compact)
		size += len(short[at])
	}
	for at, h := range history {
		if rows[h.row] == nil && at < keep {
			rows[h.row] = encode(h.row, whole)
		}
		// Detail ends for good at the first row it does not fit: a row never has less than one that closed before it.
		if more := len(rows[h.row]) - len(short[at]); at < keep || rows[h.row] != nil && size+more <= detail {
			size += more
			continue
		}
		for ; at < len(history); at++ {
			rows[history[at].row] = short[at]
		}
		break
	}
	if err != nil {
		return nil, -1, err
	}
	// A cursor is a place in the list, so rows go from its end. One of them stays to name the place.
	rest := history[min(keep, len(history)):]
	slices.SortFunc(rest, func(a, b settled) int { return a.row - b.row })
	kept := len(rest)
	for ; kept > 1 && size > limit; kept-- {
		i := rest[kept-1].row
		size -= len(rows[i]) + 1
		rows[i] = nil
	}
	if kept == len(rest) {
		return rows, -1, nil
	}
	return slices.DeleteFunc(rows, func(raw json.RawMessage) bool { return raw == nil }), rest[kept-1].row, nil
}
