package externalbindingadapt

import (
	"errors"
	"fmt"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/domainkit/outcome"
)

// WatchAction validates and normalizes an explicit watch hit action.
func WatchAction(raw assistantwire.ExternalWatchAction) (assistantwire.ExternalWatchAction, error) {
	action, err := unpack(externalbinding.ParseWatchAction(string(raw)))
	return assistantwire.ExternalWatchAction(action.Wire()), err
}

// WatchStatus validates and normalizes a watch status.
func WatchStatus(raw assistantwire.ExternalWatchStatus) (assistantwire.ExternalWatchStatus, error) {
	status, err := unpack(externalbinding.ParseWatchStatus(string(raw)))
	return assistantwire.ExternalWatchStatus(status.Wire()), err
}

// WatchInput validates and normalizes a watch rule definition.
func WatchInput(in assistantwire.ExternalWatchInput) (assistantwire.ExternalWatchInput, error) {
	var zero assistantwire.ExternalWatchInput
	ref, err := refFromWire(in.ExternalRef)
	if err != nil {
		return zero, err
	}
	filter, err := filterFromWire(in.PreFilter)
	if err != nil {
		return zero, err
	}
	action, err := unpack(externalbinding.ParseWatchAction(string(in.OnMatch)))
	if err != nil {
		return zero, err
	}
	title, err := unpack(externalbinding.ParseWatchTitle(in.Title))
	if err != nil {
		return zero, err
	}
	instruction, err := unpack(externalbinding.ParseWatchInstruction(in.Instruction))
	if err != nil {
		return zero, err
	}
	ackText, err := watchAckText(in.AckText)
	if err != nil {
		return zero, err
	}
	normalizedRef := refWire(ref)
	if ackText != "" && normalizedRef.Provider != "lark" {
		return zero, errors.New("ack_text is only available for Lark sources")
	}
	return assistantwire.ExternalWatchInput{
		Title:           title.Wire(),
		ExternalRef:     normalizedRef,
		PreFilter:       filterWire(filter),
		OnMatch:         assistantwire.ExternalWatchAction(action.Wire()),
		OneShot:         in.OneShot,
		Instruction:     instruction.Wire(),
		MachineID:       in.MachineID,
		SessionID:       in.SessionID,
		NewConversation: in.NewConversation,
		Space:           in.Space,
		AckText:         ackText,
	}, nil
}

// WatchRuleWrite validates and normalizes a REST create/update/dry-run request for /api/v1/assistant/external-watches.
// When allowCompleted is false (create), status must be omitted, active, or paused.
// When allowCompleted is true (update or dry-run candidate), status may also preserve completed.
func WatchRuleWrite(in assistantwire.ExternalWatchRuleWriteRequest, allowCompleted bool) (assistantwire.ExternalWatchUpdateSpec, error) {
	var zero assistantwire.ExternalWatchUpdateSpec
	ref, err := assistantwire.ExternalRuleRefToInternal(in.ExternalRef)
	if err != nil {
		return zero, err
	}
	normalized, err := WatchInput(assistantwire.ExternalWatchInput{
		Title:           in.Title,
		ExternalRef:     ref,
		PreFilter:       assistantwire.ExternalRulePreFilterToInternal(in.PreFilter),
		OnMatch:         assistantwire.ExternalWatchAction(in.OnMatch),
		OneShot:         in.OneShot,
		Instruction:     in.Instruction,
		MachineID:       assistantwire.ExternalWatchMachineID(in.MachineID),
		SessionID:       assistantwire.ExternalWatchSessionID(in.SessionID),
		NewConversation: in.NewConversation,
		Space:           in.Space,
	})
	if err != nil {
		return zero, err
	}
	var status assistantwire.ExternalWatchStatus
	if in.Status != "" {
		st, err := WatchStatus(assistantwire.ExternalWatchStatus(in.Status))
		if err != nil {
			return zero, err
		}
		if st == assistantwire.ExternalWatchCompleted && !allowCompleted {
			return zero, errors.New("watch status can only be set to active or paused")
		}
		status = st
	}
	return assistantwire.ExternalWatchUpdateSpec{
		Title:                 normalized.Title,
		ExternalRef:           normalized.ExternalRef,
		PreFilter:             normalized.PreFilter,
		OnMatch:               normalized.OnMatch,
		OneShot:               normalized.OneShot,
		Instruction:           normalized.Instruction,
		MachineID:             normalized.MachineID,
		SessionID:             normalized.SessionID,
		NewConversation:       normalized.NewConversation,
		Space:                 normalized.Space,
		Status:                status,
		ExpectedConfigVersion: in.ExpectedConfigVersion,
	}, nil
}

func watchAckText(raw string) (string, error) {
	text, invalid := outcome.Unpack(externalbinding.ParseWatchAckText(raw))
	if invalid == nil {
		return text.Wire(), nil
	}
	var r failureReader
	invalid.Accept(&r)
	switch r.part {
	case "ackText.encoding":
		return "", errors.New("ack_text must be valid UTF-8")
	case "ackText.length":
		return "", errors.New("ack_text must be 1 to 200 characters")
	case "ackText.control":
		return "", errors.New("ack_text must be a single line without line breaks, tabs or other control characters")
	case "ackText.mention":
		return "", errors.New("ack_text must not contain a Lark @ mention (<at>)")
	}
	return "", fmt.Errorf("invalid ack_text: %s", r.part)
}
