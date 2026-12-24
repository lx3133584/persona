package ownercard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// The cards of an exact batch (owner_action_prepare) and what its tool call is told: read from the book's batch, which
// alone says how each of its operations ended.

// ActionBatchTool is the tool the card of a whole batch names.
const ActionBatchTool = "owner_action_batch"

// Proposal is whether ix is the card of a batch or of one of its operations.
func Proposal(ix proto.Interaction) bool {
	if !ix.OwnerProposal || ix.Kind != proto.IxPermission || ix.ApprovalBatchID == "" {
		return false
	}
	return ix.ID == ActionInteractionID(ix.ApprovalBatchID, ix.ApprovalItemID) && (ix.ApprovalItemID == "") == (ix.ToolName == ActionBatchTool)
}

// ParseActions reads the operations owner_action_prepare proposes, each input in its canonical form.
func ParseActions(args json.RawMessage) ([]ActionDraft, error) {
	var in struct {
		Items []struct {
			Tool  string          `json:"tool"`
			Input json.RawMessage `json:"input"`
		} `json:"items"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("owner_action_prepare accepts exactly one JSON object")
	}
	drafts := make([]ActionDraft, 0, len(in.Items))
	for _, item := range in.Items {
		canonical, err := CanonicalAction(item.Input)
		if err != nil {
			return nil, err
		}
		if len(canonical) > MaxDisplay {
			return nil, errors.New("an item is too large to display in full; call it directly for its ordinary approval card")
		}
		drafts = append(drafts, ActionDraft{Tool: item.Tool, Input: canonical})
	}
	return drafts, nil
}

// ItemClass is the decision class of a batch's operation; setting is that of a change to one of Persona's settings.
func ItemClass(item ActionItem, setting func(input json.RawMessage) proto.DecisionClass) proto.DecisionClass {
	switch item.Tool {
	case "persona_settings":
		return setting(json.RawMessage(item.Canonical))
	case "model_profile_clear":
		return proto.DecisionIrreversible
	case "model_profile_switch", "model_profile_rollback", "model_profile_deactivate":
		return proto.DecisionMoney
	}
	if class := proto.ConnectorVerbDecisionClass(connector.WriteVerb(item.Tool)); class.Valid() {
		return class
	}
	return proto.DecisionOutward
}

// Cards are the cards batch has on the apps: one for each operation, in order, and the batch's own, last.
func (b ActionBatch) Cards() (cards []proto.Interaction) {
	card := func(itemID, tool string, input json.RawMessage) {
		notKept := false
		cards = append(cards, proto.Interaction{ID: ActionInteractionID(b.ID, itemID), MachineID: b.MachineID, SessionID: b.SessionID,
			Kind: proto.IxPermission, ToolName: tool, ToolInput: input, CreatedAt: b.CreatedAt,
			ApprovalBatchID: b.ID, ApprovalItemID: itemID, AlwaysHonored: &notKept,
			OwnerProposal: true, Resumable: true, NoExpiry: b.Persistent})
	}
	for _, item := range b.Items {
		card(item.ID, item.Tool, json.RawMessage(item.Canonical))
	}
	card("", ActionBatchTool, nil)
	return cards
}

// BuiltinDisplays is what the batch's own card shows of the operations of Persona's built-in tools.
func (b ActionBatch) BuiltinDisplays() string {
	var out strings.Builder
	for i, item := range b.Items {
		if item.Display != "" {
			fmt.Fprintf(&out, "\n\nItem %d/%d · %s\n%s", i+1, len(b.Items), item.Tool, item.Display)
		}
	}
	return out.String()
}

// allowed lists what the owner allowed of the batch.
func (b ActionBatch) allowed() string {
	var out strings.Builder
	for i, item := range b.Items {
		if item.State == ActionGranted || item.State == ActionConsumed {
			fmt.Fprintf(&out, "\nItem %d/%d · %s\nTool: %s\nArguments: %s\n", i+1, len(b.Items), item.ID, item.Tool, item.Canonical)
		}
	}
	return out.String()
}

// AllowedBefore says what the owner had allowed of the batch when the rest of it was taken back; "" for nothing.
func (b ActionBatch) AllowedBefore() string {
	if n := b.Allowed(); n > 0 {
		return fmt.Sprintf(" The user had already allowed %d of its %d operations, which stands.", n, len(b.Items))
	}
	return ""
}

// Withdrawn is withdrawn, what the batch's call is told of its withdrawal, with what the owner had allowed before it.
func (b ActionBatch) Withdrawn(withdrawn error) error {
	if b.Allowed() == 0 {
		return withdrawn
	}
	return fmt.Errorf("%w%s If one is still wanted, call its tool exactly once with the canonical arguments below, without edits.%s", withdrawn, b.AllowedBefore(), b.allowed())
}

// Approved is what the batch's call is told once the owner approved it.
func (b ActionBatch) Approved() string {
	if b.Allowed() == 0 {
		return "The batch has no remaining approved items. Execute nothing."
	}
	return "The owner approved the following exact operations. Call each listed tool exactly once in item order with the canonical arguments below, without edits, and stop at the first error. Built-in calls consume their one-shot grants and report their item position and partial result. Any other call needs its own approval. Do not retry an item after an uncertain external result.\n" + b.allowed()
}

// CardProof is the owner's press on card ix, from source.
func CardProof(ix proto.Interaction, source string) ReplyProof {
	return ReplyProof{
		AuthenticatedOwner: true,
		DirectParent:       true, // a press is bound to this exact card, stronger than a text parent
		ExactPhrase:        true, // Allow/Deny is an explicit typed answer
		EventID:            "card:" + source + ":" + ix.ID,
		BatchID:            ix.ApprovalBatchID,
		ItemID:             ix.ApprovalItemID,
	}
}

// TakenBack calls each for every card of the batches that were taken back, with how it ended.
func (book *ActionBook) TakenBack(ctx context.Context, each func(proto.Interaction, proto.Resolution)) error {
	doc, err := book.Read(ctx)
	if err != nil {
		return err
	}
	for _, batch := range doc.Batches {
		if own, _ := batch.Ended(""); own == nil || !own.TakenBack() {
			continue
		}
		for _, ix := range batch.Cards() {
			if r, _ := batch.Ended(ix.ApprovalItemID); r != nil {
				each(ix, *r)
			}
		}
	}
	return nil
}
