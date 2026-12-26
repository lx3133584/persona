package supervisepure

import (
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// RoundItemsSafe verifies every incomplete item in items is a truncated payload that
// cannot affect reply, round, or turn-boundary classification.
func RoundItemsSafe(items []proto.Item, checkSupervisionTools bool) bool {
	var uses map[string]proto.Item
	if checkSupervisionTools {
		uses = make(map[string]proto.Item)
		for _, it := range items {
			if it.Kind == proto.KindToolUse && it.ToolUseID != "" {
				uses[it.ToolUseID] = it
			}
		}
	}
	for _, it := range items {
		if it.Stored == nil || it.Stored.Complete {
			continue
		}
		if !incompleteItemSafe(it, uses, checkSupervisionTools) {
			return false
		}
	}
	return true
}

func incompleteItemSafe(it proto.Item, uses map[string]proto.Item, checkSupervisionTools bool) bool {
	if it.Wake || it.SupervisionUser || it.Injected != nil || it.Fold != nil {
		return false
	}
	switch it.Kind {
	case proto.KindToolResult:
		if !checkSupervisionTools || it.ToolUseID == "" {
			return true
		}
		use, ok := uses[it.ToolUseID]
		return ok && !transcript.ToolUseMayAffectSupervision(use)
	case proto.KindToolUse:
		if !checkSupervisionTools {
			return true
		}
		return !transcript.ToolUseMayAffectSupervision(it)
	case proto.KindThinking:
		return true
	case proto.KindImage, proto.KindVisualization:
		return it.FullSize == 0 && it.Stored != nil && it.Stored.SourceBytes <= logwire.MaxItemBytes
	default:
		return false
	}
}
