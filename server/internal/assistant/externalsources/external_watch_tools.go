package externalsources

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxview"
	"github.com/nwverse/persona/server/internal/assistant/schedule/ownerasks"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// WatchTool is the watch_source tool's name.
const WatchTool = "watch_source"

// IsWatchTool says whether name is the watch_source tool.
func IsWatchTool(name string) bool {
	return name == WatchTool
}

// WatchTools are the watch_source tool, for a conversation that may watch: not a page's routine, not a guest's.
func (c *Component) WatchTools(ctx context.Context, machine, session string) []proto.Tool {
	if machine == "" || session == "" {
		return nil
	}
	if _, ok := c.host.Store().(WatchStore); !ok {
		return nil
	}
	if c.host.IsPageRoutineConversation(ctx, machine, session) || c.host.IsGuest(ctx, machine, session) {
		return nil
	}
	return c.host.ToolsNamed(ctx, WatchTool)
}

type watchSourceInput struct {
	Action          string                      `json:"action"`
	WatchID         w.ExternalWatchID           `json:"watch_id,omitempty"`
	Title           string                      `json:"title,omitempty"`
	Ref             *w.ExternalRef              `json:"external_ref,omitempty"`
	Kinds           []string                    `json:"kinds,omitempty"`
	ChatKinds       []w.ExternalChatKind        `json:"chat_kinds,omitempty"`
	AtMe            *w.ExternalBoolFlag         `json:"at_me,omitempty"`
	Senders         []string                    `json:"senders,omitempty"`
	Keywords        []string                    `json:"keywords,omitempty"`
	ContentRegexes  []string                    `json:"content_regexes,omitempty"`
	URLRegexes      []string                    `json:"url_regexes,omitempty"`
	Mentions        []string                    `json:"mentions,omitempty"`
	Exclude         *w.ExternalPreFilterExclude `json:"exclude,omitempty"`
	OnMatch         w.ExternalWatchAction       `json:"on_match,omitempty"`
	OneShot         bool                        `json:"one_shot,omitempty"`
	Instruction     string                      `json:"instruction,omitempty"`
	NewConversation bool                        `json:"new_conversation,omitempty"`
	Status          w.ExternalWatchStatus       `json:"status,omitempty"`
	UserRequested   bool                        `json:"user_requested,omitempty"`
	AckText         string                      `json:"ack_text,omitempty"`
}

// RunWatchTool runs watch_source for call.
func (c *Component) RunWatchTool(ctx context.Context, call w.ToolCall, raw json.RawMessage) proto.ToolResult {
	if c.host.IsPageRoutineConversation(ctx, call.MachineID, call.SessionID) || c.host.IsGuest(ctx, call.MachineID, call.SessionID) {
		return proto.TextResult("watch_source is not available in this conversation.", true)
	}
	if err := c.host.DispatchScheduleGuard(ctx, call.MachineID, call.SessionID); err != nil {
		return proto.TextResult(err.Error(), true)
	}
	store, ok := c.host.Store().(WatchStore)
	if !ok {
		return proto.TextResult("External watches are unavailable.", true)
	}
	var in *watchSourceInput
	if err := jsonv2.Unmarshal(raw, &in, jsonv2.RejectUnknownMembers(true)); err != nil || in == nil {
		return proto.TextResult("invalid watch_source arguments", true)
	}
	space, _ := c.host.KnownSpace(ctx, call.SessionID)
	if strings.TrimSpace(in.AckText) != "" && slices.Contains([]string{"pause", "resume", "delete"}, in.Action) {
		return proto.TextResult("ack_text can only be set when creating a rule; to change it, delete the rule and create it again", true)
	}
	switch in.Action {
	case "list":
		if in.WatchID != "" || in.Ref != nil || len(in.Kinds) != 0 || len(in.ChatKinds) != 0 || in.AtMe != nil || len(in.Senders) != 0 || len(in.Keywords) != 0 || len(in.ContentRegexes) != 0 || len(in.URLRegexes) != 0 || len(in.Mentions) != 0 || in.Exclude != nil || in.OnMatch != "" || in.AckText != "" {
			return proto.TextResult("list accepts only an optional status filter", true)
		}
		var status w.ExternalWatchStatus
		if in.Status != "" {
			var err error
			status, err = externalbindingadapt.WatchStatus(in.Status)
			if err != nil {
				return proto.TextResult(err.Error(), true)
			}
		}
		list, err := store.ListExternalWatches(ctx, space, status)
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		return watchToolJSONResult(map[string]any{"watches": list})
	case "create":
		text, err := c.createExternalWatchTool(ctx, call, store, space, in)
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		return proto.TextResult(text, false)
	case "pause":
		if in.WatchID == "" {
			return proto.TextResult("pause requires watch_id", true)
		}
		changed := false
		var (
			saved w.ExternalWatch
			err   error
		)
		if guarded, ok := store.(WatchGuardedMutationStore); ok {
			saved, changed, err = guarded.SetExternalWatchStatusGuarded(ctx, in.WatchID, w.ExternalWatchPaused, time.Now().UTC(), externalsourcestore.ExternalWatchMutationCond{
				CheckSpace:    true,
				ExpectedSpace: space,
			})
		} else {
			existing, found, readErr := store.ExternalWatch(ctx, in.WatchID)
			if readErr != nil {
				return proto.TextResult(readErr.Error(), true)
			}
			if !found || existing.Space != space {
				return proto.TextResult(externalsourcestore.ErrWatchNotFound.Error(), true)
			}
			if existing.Status == w.ExternalWatchCompleted {
				return proto.TextResult(externalsourcestore.ErrWatchAlreadyCompleted.Error(), true)
			}
			saved = existing
			if existing.Status != w.ExternalWatchPaused {
				saved, err = store.SetExternalWatchStatus(ctx, in.WatchID, w.ExternalWatchPaused, time.Now().UTC())
				changed = err == nil
			}
		}
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		if changed {
			c.host.WatchesChanged(ctx)
		}
		return watchToolJSONResult(map[string]any{"watch": saved})
	case "resume":
		text, err := c.resumeExternalWatchTool(ctx, call, store, space, in)
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		return proto.TextResult(text, false)
	case "delete":
		if in.WatchID == "" {
			return proto.TextResult("delete requires watch_id", true)
		}
		var err error
		if guarded, ok := store.(WatchGuardedMutationStore); ok {
			err = guarded.DeleteExternalWatchGuarded(ctx, in.WatchID, externalsourcestore.ExternalWatchMutationCond{
				CheckSpace:    true,
				ExpectedSpace: space,
			})
		} else {
			existing, found, readErr := store.ExternalWatch(ctx, in.WatchID)
			if readErr != nil {
				return proto.TextResult(readErr.Error(), true)
			}
			if !found || existing.Space != space {
				return proto.TextResult(externalsourcestore.ErrWatchNotFound.Error(), true)
			}
			err = store.DeleteExternalWatch(ctx, in.WatchID)
		}
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		c.host.WatchesChanged(ctx)
		return watchToolJSONResult(map[string]any{"deleted": true, "watch_id": in.WatchID})
	default:
		return proto.TextResult("action must be create, list, pause, resume, or delete", true)
	}
}

func (c *Component) createExternalWatchTool(ctx context.Context, call w.ToolCall, store WatchStore, space string, in *watchSourceInput) (string, error) {
	if in.Ref == nil {
		return "", errors.New("create requires external_ref")
	}
	if strings.TrimSpace(string(in.OnMatch)) == "" {
		return "", errors.New("create requires explicit on_match: notify or wake")
	}
	spec := w.ExternalWatchInput{
		Title:       in.Title,
		ExternalRef: *in.Ref,
		PreFilter: w.ExternalPreFilter{
			Kinds:          in.Kinds,
			ChatKinds:      in.ChatKinds,
			AtMe:           in.AtMe,
			Senders:        in.Senders,
			Keywords:       in.Keywords,
			ContentRegexes: in.ContentRegexes,
			URLRegexes:     in.URLRegexes,
			Mentions:       in.Mentions,
			Exclude:        in.Exclude,
		},
		OnMatch:         in.OnMatch,
		OneShot:         in.OneShot,
		Instruction:     in.Instruction,
		MachineID:       w.ExternalWatchMachineID(call.MachineID),
		SessionID:       w.ExternalWatchSessionID(call.SessionID),
		NewConversation: in.NewConversation,
		Space:           space,
		AckText:         in.AckText,
	}
	normalized, err := externalbindingadapt.WatchInput(spec)
	if err != nil {
		return "", err
	}
	l := c.host.Lang(ctx)
	if normalized.Title == "" {
		normalized.Title = inboxview.WatchSourceLabel(l, normalized.ExternalRef)
	}
	id := w.ExternalWatchID("watch_" + randomHex(8))
	apply := func(ctx context.Context) (string, error) {
		saved, err := store.CreateExternalWatch(ctx, id, normalized, time.Now().UTC())
		if err != nil {
			return "", err
		}
		c.host.WatchesChanged(ctx)
		raw, err := json.Marshal(map[string]any{"watch": saved})
		return string(raw), err
	}
	autoReply := normalized.AckText != ""
	summary := ownerasks.ExternalWatchApprovalSummary(l, false, inboxview.WatchApprovalSourceLabel(l, normalized.ExternalRef), normalized)
	if !autoReply {
		if cardpolicy.InternalWatchEligible(c.host.InternalFleetAutonomyCallerOK(ctx, call.MachineID, call.SessionID), space, normalized.Space, string(normalized.OnMatch)) {
			var out string
			err := c.host.AuditFleetAutonomy(ctx, call.MachineID, call.SessionID, WatchTool, "watch_source.create", string(id), summary,
				json.RawMessage("null"), reversibleSettingJSON(normalized), WatchTool,
				reversibleSettingJSON(map[string]any{"action": "delete", "watch_id": id}),
				proto.DecisionDirection, func(saveCtx context.Context) error {
					var saveErr error
					out, saveErr = apply(saveCtx)
					return saveErr
				})
			return out, err
		}
		c.host.Logf("external watch: watch_source create %s on %s/%s (%s, on_match=%s) applied without confirmation card",
			id, call.MachineID, call.SessionID, normalized.Title, normalized.OnMatch)
		return apply(ctx)
	}
	shown, err := json.Marshal(map[string]any{"action": "create", "watch": normalized})
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	outcome, err := c.host.WaitPreparedCard(ctx, proto.Interaction{
		ID:            "ix_" + randomHex(6),
		MachineID:     call.MachineID,
		SessionID:     call.SessionID,
		Kind:          proto.IxPermission,
		ToolName:      WatchTool,
		Summary:       summary,
		ToolInput:     shown,
		SessionTitle:  "Persona",
		DecisionClass: proto.DecisionOutward,
		OutwardWrite:  true,
		CreatedAt:     now,
		ExpiresAt:     now.Add(c.host.CardWait()),
	}, approvalops.Operation{
		Replacement: call.MachineID + "\x00" + call.SessionID + "\x00watch\x00new\x00" + normalized.Title,
		Denied:      i18n.T(l, "assistant-external_watches.declined"),
		Unanswered:  prompts.RenderSettingUnanswered(),
		Apply: func(ctx context.Context, _ proto.Resolution) (string, error) {
			return apply(ctx)
		},
	})
	return outcome.Text, err
}

func (c *Component) resumeExternalWatchTool(ctx context.Context, call w.ToolCall, store WatchStore, space string, in *watchSourceInput) (string, error) {
	if in.WatchID == "" {
		return "", errors.New("resume requires watch_id")
	}
	existing, found, err := store.ExternalWatch(ctx, in.WatchID)
	if err != nil {
		return "", err
	}
	if !found || existing.Space != space {
		return "", externalsourcestore.ErrWatchNotFound
	}
	expectedVersion := w.ExternalWatchConfigVersionOf(existing)
	apply := func(ctx context.Context) (string, error) {
		changed := false
		var (
			saved w.ExternalWatch
			err   error
		)
		if guarded, ok := store.(WatchGuardedMutationStore); ok {
			saved, changed, err = guarded.SetExternalWatchStatusGuarded(ctx, in.WatchID, w.ExternalWatchActive, time.Now().UTC(), externalsourcestore.ExternalWatchMutationCond{
				CheckSpace:            true,
				ExpectedSpace:         space,
				ExpectedConfigVersion: expectedVersion,
			})
			if err != nil {
				if errors.Is(err, externalsourcestore.ErrWatchNotFound) || errors.Is(err, externalsourcestore.ErrWatchStale) {
					return "", approvalops.ErrStale
				}
				return "", err
			}
		} else {
			cur, ok, readErr := store.ExternalWatch(ctx, in.WatchID)
			if readErr != nil {
				return "", readErr
			}
			if !ok || cur.Space != space || w.ExternalWatchConfigVersionOf(cur) != expectedVersion {
				return "", approvalops.ErrStale
			}
			saved = cur
			if cur.Status != w.ExternalWatchActive {
				saved, err = store.SetExternalWatchStatus(ctx, in.WatchID, w.ExternalWatchActive, time.Now().UTC())
				changed = err == nil
			}
			if err != nil {
				if errors.Is(err, externalsourcestore.ErrWatchNotFound) || errors.Is(err, externalsourcestore.ErrWatchStale) {
					return "", approvalops.ErrStale
				}
				return "", err
			}
		}
		if changed {
			c.host.WatchesChanged(ctx)
		}
		raw, err := json.Marshal(map[string]any{"watch": saved})
		return string(raw), err
	}
	autoReply := existing.AckText != ""
	l := c.host.Lang(ctx)
	summary := ownerasks.ExternalWatchApprovalSummary(l, true, inboxview.WatchApprovalSourceLabel(l, existing.ExternalRef), existing.ExternalWatchInput)
	if !autoReply {
		if cardpolicy.InternalWatchEligible(c.host.InternalFleetAutonomyCallerOK(ctx, call.MachineID, call.SessionID), space, existing.Space, string(existing.OnMatch)) {
			var out string
			err := c.host.AuditFleetAutonomy(ctx, call.MachineID, call.SessionID, WatchTool, "watch_source.resume", string(existing.ID), summary,
				reversibleSettingJSON(existing.Status), reversibleSettingJSON(w.ExternalWatchActive), WatchTool,
				reversibleSettingJSON(map[string]any{"action": "pause", "watch_id": existing.ID}),
				proto.DecisionDirection, func(saveCtx context.Context) error {
					var saveErr error
					out, saveErr = apply(saveCtx)
					return saveErr
				})
			return out, err
		}
		c.host.Logf("external watch: watch_source resume %s on %s/%s (%s, on_match=%s) applied without confirmation card",
			existing.ID, call.MachineID, call.SessionID, existing.Title, existing.OnMatch)
		return apply(ctx)
	}
	shown, err := json.Marshal(map[string]any{"action": "resume", "watch": existing})
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	outcome, err := c.host.WaitPreparedCard(ctx, proto.Interaction{
		ID:            "ix_" + randomHex(6),
		MachineID:     call.MachineID,
		SessionID:     call.SessionID,
		Kind:          proto.IxPermission,
		ToolName:      WatchTool,
		Summary:       summary,
		ToolInput:     shown,
		SessionTitle:  "Persona",
		DecisionClass: proto.DecisionOutward,
		OutwardWrite:  true,
		CreatedAt:     now,
		ExpiresAt:     now.Add(c.host.CardWait()),
	}, approvalops.Operation{
		Replacement: call.MachineID + "\x00" + call.SessionID + "\x00watch\x00" + string(existing.ID),
		Denied:      i18n.T(l, "assistant-external_watches.declined"),
		Unanswered:  prompts.RenderSettingUnanswered(),
		Apply: func(ctx context.Context, _ proto.Resolution) (string, error) {
			return apply(ctx)
		},
	})
	return outcome.Text, err
}

func watchToolJSONResult(v any) proto.ToolResult {
	raw, err := json.Marshal(v)
	if err != nil {
		return proto.TextResult(fmt.Sprintf("encode watch result: %v", err), true)
	}
	return proto.TextResult(string(raw), false)
}
