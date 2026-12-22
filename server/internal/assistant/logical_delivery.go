package assistant

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type logicalDeliveryStore interface {
	RequeueClaimedConversationInput(context.Context, string, string, int64, db.ConversationInput, string) error
	ConversationInputClaimCurrent(context.Context, string, string, int64, db.ConversationInput) (bool, error)
	ResolveClaimedConversationDelivery(context.Context, string, string, int64, db.ConversationInput, string, string) error
	ResolveHistoricalConversationDelivery(context.Context, string, string, int64, db.ConversationInput, string) error
	NoteConversationInputBlocked(context.Context, string, string, int64, db.ConversationInput, string) error
	ResolveConversationInputManually(context.Context, string, string, string, db.ConversationInputResolution) error
}

// What a node's answer to a message says became of it (physicalSendOutcome). Only physicalSendDelivered is a delivery:
// a queued one waits behind the receiver's turn, and a repeat that was not sent, an answer that says the send failed or
// one this manager does not know proves nothing. That is the zero value.
const (
	physicalSendUnproven = iota
	physicalSendDelivered
	physicalSendQueued
	physicalSendRefused
)

// physicalSendReceipt is every field of a send's answer that says something about its delivery: session.send's ok with
// queued, waits_on_computer and compact_after_turn, assistant.send's session_id with queued and existed, a runtime's
// sent, and the hub's or the logical queue's delivered and duplicate.
type physicalSendReceipt struct {
	OK               *bool           `json:"ok"`
	SessionID        string          `json:"session_id"`
	Sent             bool            `json:"sent"`
	Delivered        string          `json:"delivered"`
	Queued           bool            `json:"queued"`
	WaitsOnComputer  bool            `json:"waits_on_computer"`
	CompactAfterTurn bool            `json:"compact_after_turn"`
	Duplicate        bool            `json:"duplicate"`
	Existed          bool            `json:"existed"`
	Rejected         bool            `json:"rejected"`
	Error            json.RawMessage `json:"error"`
	Code             string          `json:"code"`
}

// physicalSendOutcome reads a send's answer. A delivery needs positive evidence, in a form this manager knows.
func physicalSendOutcome(res json.RawMessage) int {
	switch string(bytes.Join(bytes.Fields(res), nil)) {
	case "", "null", "{}":
		// A finished send with nothing to say: a call without a result, and the hub's own answer to a confirmed or
		// already confirmed session.send_once (hub/assistant_channels.go).
		return physicalSendDelivered
	}
	var r *physicalSendReceipt
	if json.Unmarshal(res, &r) != nil || r == nil {
		return physicalSendUnproven
	}
	failed := r.OK != nil && !*r.OK || r.Code != "" || len(r.Error) > 0 && string(r.Error) != "null"
	taken := r.OK != nil && *r.OK || r.SessionID != "" || r.Sent
	switch r.Delivered {
	case "", "yes":
		taken = taken || r.Delivered == "yes"
	case "none":
		if r.Sent {
			return physicalSendUnproven // it contradicts itself
		}
		return physicalSendRefused
	case logicalDeliveredLater:
		r.Queued = true
	default: // unknown, or a word of another version
		return physicalSendUnproven
	}
	switch {
	case r.Rejected && !r.Sent && r.Delivered == "":
		return physicalSendRefused
	case failed, r.Rejected:
		return physicalSendUnproven
	case r.Queued, r.WaitsOnComputer, r.CompactAfterTurn:
		return physicalSendQueued
	case r.Duplicate && !r.Sent, r.Existed, !taken:
		return physicalSendUnproven
	}
	return physicalSendDelivered
}

var errPhysicalSendRefused = errors.New("the receiving conversation refused the message")

func (s *Service) logicalBlockedInput(ctx context.Context, st logicalSwitchStore, c *db.LogicalConversation) *db.ConversationInput {
	if c == nil {
		return nil
	}
	input, err := st.ConversationUnresolvedInput(ctx, c.MachineID, c.SessionID)
	if err != nil {
		return &db.ConversationInput{BlockedReason: "delivery diagnostics unavailable"}
	}
	return input
}

func (s *Service) reconcileLogicalInput(ctx context.Context, st logicalSwitchStore, c *db.LogicalConversation, active logwire.Segment, input db.ConversationInput) error {
	delivery, ok := st.(logicalDeliveryStore)
	if !ok {
		return logicalRefusal(ctx, "unavailable")
	}
	// Uncertain is bounded: past its deadline the same attempt expires (CAS) and the queue goes on.
	blocked := func(reason string) error {
		if err := delivery.NoteConversationInputBlocked(ctx, c.MachineID, c.SessionID, c.Epoch, input, reason); err != nil {
			return err
		}
		return s.expireLogicalInput(ctx, st, c, input, reason)
	}
	if input.DispatchSegment == "" || input.DispatchMachine == "" || input.DispatchSession == "" || input.DispatchEpoch <= 0 {
		return blocked("original dispatch identity unknown; explicit audited resolution required")
	}
	raw, err := s.logicalPhysical(readOnlyPhysical(ctx), input.DispatchMachine, "assistant.segment.input", map[string]any{"session_id": input.DispatchSession, "client_msg_id": input.ClientMsgID})
	var receipt struct {
		Accepted bool `json:"accepted"`
		Rejected bool `json:"rejected"`
	}
	if err != nil {
		return blocked("original dispatch receipt unavailable; automatic replay disabled")
	}
	if json.Unmarshal(raw, &receipt) != nil || receipt.Accepted && receipt.Rejected {
		return blocked("invalid original dispatch receipt; automatic replay disabled")
	}
	if !receipt.Accepted && !receipt.Rejected {
		return blocked("original dispatch receipt absent; delivery remains uncertain; automatic replay disabled")
	}
	carrier, carries := queuedLaterCarrier(c, input)
	if carries && receipt.Rejected {
		s.endCarriedLater(ctx, carrier)
	}
	outcome := "rejected"
	if receipt.Accepted {
		outcome = "accepted"
	}
	operation := ""
	if input.DispatchEpoch < c.Epoch {
		err = delivery.ResolveHistoricalConversationDelivery(ctx, c.MachineID, c.SessionID, c.Epoch, input, outcome)
	} else {
		if input.DispatchEpoch != c.Epoch || input.DispatchSegment != active.ID || input.DispatchMachine != active.MachineID || input.DispatchSession != active.SessionID {
			return blocked("dispatch identity conflicts with current activation; explicit audited resolution required")
		}
		if c.Switch != nil && c.Switch.Phase == "active" && c.Switch.ExpectedEpoch+1 == c.Epoch && c.Switch.TargetSegment == input.DispatchSegment {
			operation = c.Switch.OperationID
		}
		if receipt.Rejected && operation == "" {
			if retry, err := s.requeueRejectedCroppedRelay(ctx, st, c, input); retry || err != nil {
				return err // periodic sweep retries; a positive rejection must not trigger a tight loop
			}
		}
		err = delivery.ResolveClaimedConversationDelivery(ctx, c.MachineID, c.SessionID, c.Epoch, input, operation, outcome)
	}
	if err != nil {
		return err
	}
	if carries && receipt.Accepted {
		// The node records an input it only queued as accepted too, so the segment's transcript says what was read.
		// Not there yet, the claim stands until the carrying relay's look or confirmCarriedLater finds it.
		if !s.settleCarriedLaterIfLanded(ctx, carrier, s.segmentTranscript(input)) {
			s.holdCarriedLater(ctx, carrier)
		}
	}
	next, err := st.LogicalConversation(ctx, c.MachineID, c.SessionID)
	if err != nil {
		return err
	}
	s.logicalRebind(ctx, next)
	if operation != "" && outcome == "rejected" && c.Switch != nil && clearIntent(c.Switch) == nil {
		s.logicalSwitchRejectedNotice(ctx, cmp.Or(next, c), c.Switch, "first turn refused")
	}
	s.logicalChanged()
	s.publishSoon()
	s.historyWake()
	if receipt.Rejected {
		s.logicalInputFailed(ctx, st, c.MachineID, c.SessionID, input.ClientMsgID)
	}
	return nil
}

type refusedLogicalRelayStore interface {
	RequeueRefusedConversationRelayInput(context.Context, string, string, int64, db.ConversationInput) error
}

func (s *Service) requeueRejectedCroppedRelay(ctx context.Context, st logicalSwitchStore, c *db.LogicalConversation, input db.ConversationInput) (bool, error) {
	var queued logicalInput
	if json.Unmarshal(input.Payload, &queued) != nil || queued.Method != DeviceAssistantSend || queued.Wake == nil || queued.Wake.Signals == "" {
		return false, nil
	}
	once, _ := queued.Params["once_id"].(string)
	if once == "" || input.ClientMsgID != proto.SegmentOnceIDPrefix+once || queued.Wake.To != c.SessionID {
		return false, nil
	}
	msg, err := s.boundLogicalRelay(ctx, c.MachineID, c.SessionID, once)
	if errors.Is(err, errStandalonePermissionStale) {
		return false, nil // a withdrawn relay no longer authorizes retry
	}
	if err != nil || msg.LogicalReceipt == nil {
		return false, err
	}
	if msg.LogicalReceipt.Hash != sha256.Sum256(input.Payload) {
		return false, nil
	}
	retry, ok := st.(refusedLogicalRelayStore)
	if !ok {
		return false, errAskBoundaryRetry
	}
	return true, retry.RequeueRefusedConversationRelayInput(ctx, c.MachineID, c.SessionID, c.Epoch, input)
}

func (s *Service) logicalDeliveryRoutes() {
	s.handle("POST /api/v1/assistant/conversations/{id}/inputs/resolve", func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, 403, i18n.Err("assistant-model_pick.err_role"))
			return
		}
		machine, session := r.URL.Query().Get("machine_id"), r.PathValue("id")
		st, ok := s.store().(logicalSwitchStore)
		delivery, capable := s.store().(logicalDeliveryStore)
		if !ok || !capable || machine == "" {
			apierr.Call(w, logicalRefusal(r.Context(), "unavailable"))
			return
		}
		c, err := st.LogicalConversation(r.Context(), machine, session)
		if err != nil {
			apierr.Call(w, err)
			return
		}
		if c == nil || c.Deleted || c.MachineID != machine || c.SessionID != session || !s.models().KeepsPickOn(r.Context(), session, machine) {
			apierr.Call(w, logicalRefusal(r.Context(), "unavailable"))
			return
		}
		var p db.ConversationInputResolution
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil {
			apierr.Write(w, 400, err)
			return
		}
		actor, _ := json.Marshal(models.RequestActor(r))
		if err := delivery.ResolveConversationInputManually(r.Context(), machine, session, string(actor), p); err != nil {
			if err == db.ErrConversationEpoch || err == db.ErrConversationSwitchBusy || err == db.ErrConversationRowLocked {
				apierr.Write(w, 409, err)
			} else {
				apierr.Write(w, 400, err)
			}
			return
		}
		s.logicalChanged()
		s.historyWake()
		apierr.WriteJSON(w, map[string]any{"request_id": p.RequestID, "action": p.Action, "recorded": true})
	})
}
