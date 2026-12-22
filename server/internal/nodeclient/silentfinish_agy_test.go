package nodeclient

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type agyBatch struct {
	Name  string
	Ends  bool
	Steps []json.RawMessage
}

// agyBatches is shared with the companion (integrations/antigravity/test/silent-finish.test.js): the hook here ends agy's
// turn, and the companion must take exactly those turns as over.
func agyBatches(t *testing.T) (batches []agyBatch) {
	t.Helper()
	raw, err := os.ReadFile("../transcript/silentfinish/testdata/agy_batches.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var b agyBatch
		if err := json.Unmarshal(line, &b); err != nil {
			t.Fatal(err)
		}
		batches = append(batches, b)
	}
	return batches
}

func agyHookEnds(t *testing.T, transcript []byte) bool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(path, transcript, 0o600); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]any{"transcriptPath": path, "invocationNum": 1})
	return agySilentFinish("PreInvocation", input)
}

func TestAgyHookEndsTheSharedBatches(t *testing.T) {
	for _, b := range agyBatches(t) {
		if got := agyHookEnds(t, append(bytes.Join(b.stepLines(), []byte("\n")), '\n')); got != b.Ends {
			t.Errorf("%s: the hook ends the turn = %v, want %v", b.Name, got, b.Ends)
		}
	}
}

// What is recorded behind a batch before agy asks the hook is for the model, whatever the batch was.
func TestAgyHookGoesOnBehindANotice(t *testing.T) {
	for _, b := range agyBatches(t) {
		for name, step := range map[string]string{
			"an older task's notice": `{"step_index":90,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"Task id \"a/task-1\" finished with result: ok"}`,
			"a queued input":         `{"step_index":90,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"One more thing"}`,
		} {
			if agyHookEnds(t, append(bytes.Join(append(b.stepLines(), []byte(step)), []byte("\n")), '\n')) {
				t.Errorf("%s, then %s: the hook ends the turn", b.Name, name)
			}
		}
	}
}

func (b agyBatch) stepLines() (lines [][]byte) {
	for _, step := range b.Steps {
		lines = append(lines, step)
	}
	return lines
}

// A batch longer than the first read is read whole, as the companion has it, and what it ends on still counts.
func TestAgyHookReadsALongBatchWhole(t *testing.T) {
	big, _ := json.Marshal(strings.Repeat("log line ", 600_000)) // 5.4 MB
	for _, b := range agyBatches(t) {
		if b.Name != "before a parallel call" && b.Name != "before a failed call" && b.Name != "beside a push" {
			continue
		}
		lines := b.stepLines()
		last := map[string]json.RawMessage{}
		if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil {
			t.Fatal(err)
		}
		last["content"] = big
		lines[len(lines)-1], _ = json.Marshal(last)
		if got := agyHookEnds(t, append(bytes.Join(lines, []byte("\n")), '\n')); got != b.Ends {
			t.Errorf("%s, 5 MB long: the hook ends the turn = %v, want %v", b.Name, got, b.Ends)
		}
	}
}
