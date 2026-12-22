package prompts

import (
	"strings"
	"testing"
)

// A silent finish ends the turn (internal/transcript/silentfinish), so no prompt may ask for text after it: that
// sentence was one whole model request over the full context. Every surface that can close a supervision turn has to
// say that the call is the end.
func TestSilentSupervisionFinishEndsTheTurn(t *testing.T) {
	surfaces := map[string]string{
		"tool":            Tool("supervision_finish").Description,
		"SOTA tool":       SOTATool("supervision_finish", "").Description,
		"pointer":         RenderSupervisionPointer(SupervisionParts{Main: true}),
		"guided pointer":  RenderGuidedSupervisionPointer(),
		"policy":          RenderSupervisionInstructions(),
		"autonomous rule": RenderSupervisionInstructionsFor(SupervisionParts{Main: true, Autonomous: true}),
	}
	for _, lang := range []string{"English", "zh-Hans", "ja", "日本語"} {
		surfaces["routed card "+lang] = RenderRoutedCard(RoutedCard{Language: lang, Answer: true, InteractionID: "ix1", Machine: "m", SessionID: "s"})
		surfaces["external info "+lang] = RenderNeedsUserExternalInfo(NeedsUserExternalInfo{Language: lang, Summary: "new fact", PendingQuestion: "q"})
	}
	ends := []string{"ends the turn", "end the turn", "End quiet turns", "结束本轮", "このターンを終えて"}
	for name, text := range surfaces {
		said := name == "SOTA tool" || name == "tool" // the call's own description
		said = said || strings.Contains(text, "supervision_finish")
		ending := false
		for _, want := range ends {
			ending = ending || strings.Contains(text, want)
		}
		if !said || !ending {
			t.Errorf("%s does not say that a silent finish ends the turn:\n%s", name, text)
		}
		for _, old := range []string{"closing sentence", "closing line", "Gemini/Antigravity", "收尾句", "极短收尾", "締めの文"} {
			if strings.Contains(text, old) {
				t.Errorf("%s still asks for text after a silent finish (%q):\n%s", name, old, text)
			}
		}
	}
}
