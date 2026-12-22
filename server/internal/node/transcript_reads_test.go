package node

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/transcript"
)

// failsFrom is a transcript whose reads fail once they come to byte at.
type failsFrom struct {
	io.ReaderAt
	at  int64
	err error
}

func (f failsFrom) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) <= f.at {
		return f.ReaderAt.ReadAt(p, off)
	}
	n, err := f.ReaderAt.ReadAt(p[:max(f.at-off, 0)], off)
	if err == nil {
		err = f.err
	}
	return n, err
}

// A read that fails midway, or comes to less than the transcript holds, is told; one past its end is not a failure.
func TestTranscriptReadsTellsWhatWasNotRead(t *testing.T) {
	next := `{"type":"user","uuid":"u2","parentUuid":"r1","timestamp":"2026-01-01T13:00:00Z","message":{"role":"user","content":"Go on"}}`
	file := strings.Join([]string{refusalStopPrompt, pastTheTail(), refusalStopRow, next}, "\n") + "\n"
	size := int64(len(file))
	failed := errors.New("input/output error")
	for _, tc := range []struct {
		name string
		from io.ReaderAt
		want error
	}{
		{"it fails midway", failsFrom{strings.NewReader(file), size / 2, failed}, failed},
		{"it is shorter by now", strings.NewReader(file[:size/2]), io.ErrUnexpectedEOF},
		{"it is read whole", strings.NewReader(file), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &transcriptReads{ReaderAt: tc.from, size: size}
			refused, stood := transcript.RefusedSince(r, size, nil, time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC))
			if !errors.Is(r.err, tc.want) || (r.err == nil) != (tc.want == nil) {
				t.Errorf("told %v, want %v", r.err, tc.want)
			}
			if tc.want == nil && (!refused || !stood) {
				t.Errorf("read whole: refused %t, stood %t", refused, stood)
			}
		})
	}
	r := &transcriptReads{ReaderAt: strings.NewReader(file), size: size}
	if n, err := r.ReadAt(make([]byte, 16), size-8); n != 8 || err != io.EOF || r.err != nil {
		t.Errorf("a read past the end: %d, %v, told %v", n, err, r.err)
	}
}

func TestQuickMetaTellsWhatWasNotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), refusalTurnID+".jsonl")
	st := writeLines(t, path, []string{refusalStopPrompt, pastTheTail(), refusalStopRow})
	if m, err := readQuickMetaWhole(path, st, quickMeta{}); err != nil || !m.refused() {
		t.Fatalf("read whole: refused %t, %v", m.refused(), err)
	}
	if err := os.Truncate(path, st.Size()/2); err != nil {
		t.Fatal(err)
	}
	if _, err := readQuickMetaWhole(path, st, quickMeta{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("shorter by now: %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := readQuickMetaWhole(path, st, quickMeta{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gone: %v, want %v", err, os.ErrNotExist)
	}
}
