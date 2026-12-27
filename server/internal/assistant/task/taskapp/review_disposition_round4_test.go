package taskapp

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestRound4ReviewReplyFullKeepsArtifactLocator(t *testing.T) {
	got := ReviewReplyFull("note", []assistantwire.ReviewCheck{{
		Criterion: "deploy", Met: false,
		Artifacts: []assistantwire.CriterionArtifact{{
			Kind: assistantwire.CriterionArtifactKindDeploy, Build: "build-42", HeadOid: strings.Repeat("a", 40),
		}},
	}})
	for _, want := range []string{"artifact deploy: build-42", strings.Repeat("a", 40)} {
		if !strings.Contains(got, want) {
			t.Fatalf("reply %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "artifact deploy: deploy") {
		t.Fatalf("deploy build was replaced by kind: %s", got)
	}

	file := ReviewReplyFull("", []assistantwire.ReviewCheck{{
		Criterion: "file", Met: true,
		Artifacts: []assistantwire.CriterionArtifact{{
			Kind: assistantwire.CriterionArtifactKindFile, Path: "/wt/app/x.go", MachineID: "box",
		}},
	}})
	if !strings.Contains(file, "artifact file: /wt/app/x.go on box") {
		t.Fatalf("file locator lost path/machine: %s", file)
	}

	pr := ReviewReplyFull("", []assistantwire.ReviewCheck{{
		Criterion: "pr", Met: true,
		Artifacts: []assistantwire.CriterionArtifact{{
			Kind: assistantwire.CriterionArtifactKindPr, URL: "https://example/pr/1", HeadOid: "abc123",
		}},
	}})
	if !strings.Contains(pr, "https://example/pr/1 abc123") {
		t.Fatalf("pr locator lost URL/head: %s", pr)
	}
}
