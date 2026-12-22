package externalsources

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxview"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// The external source tools' names.
const (
	ReadTool  = "external_sources_read"
	WriteTool = "external_sources_write"
)

// IsSourceTool says whether name is one of the external source tools.
func IsSourceTool(name string) bool {
	return name == ReadTool || name == WriteTool
}

// ToolCaller says whether the external source tools serve session on machine. The rules can read and affect multiple
// directions. Only the owner's main conversation, on its configured machine, can discover or call these tools.
func (c *Component) ToolCaller(ctx context.Context, machine, session string) bool {
	if machine == "" || session == "" {
		return false
	}
	return c.host.MainOn(ctx, machine, session)
}

// SourceTools are the external source tools, for the main conversation alone (ToolCaller).
func (c *Component) SourceTools(ctx context.Context, machine, session string) []proto.Tool {
	if !c.ToolCaller(ctx, machine, session) {
		return nil
	}
	return c.host.ToolsNamed(ctx, ReadTool, WriteTool)
}

type externalSourceChangeStore interface {
	SourceStore
	ChangeExternalBinding(context.Context, w.ExternalBinding, *w.ExternalBindingInput) error
	ChangeExternalSourcePolicy(context.Context, w.ExternalScopedPolicy, w.ExternalPolicy) error
}

// RunSourceTool runs external_sources_read or external_sources_write for call.
func (c *Component) RunSourceTool(ctx context.Context, call w.ToolCall, raw json.RawMessage) proto.ToolResult {
	if !c.ToolCaller(ctx, call.MachineID, call.SessionID) {
		return proto.TextResult("Manage external source routing from the main Persona conversation.", true)
	}
	store, ok := c.host.Store().(SourceStore)
	if !ok {
		return proto.TextResult("External source routing is unavailable.", true)
	}
	if call.Name == ReadTool {
		result, err := readExternalSources(ctx, store, raw)
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		text, err := json.Marshal(result)
		if err != nil {
			return proto.TextResult(err.Error(), true)
		}
		return proto.TextResult(string(text), false)
	}
	writer, ok := store.(externalSourceChangeStore)
	if !ok {
		return proto.TextResult("External source routing is unavailable.", true)
	}
	text, err := c.writeExternalSources(ctx, call, writer, raw)
	if err != nil {
		return proto.TextResult(err.Error(), true)
	}
	return proto.TextResult(text, false)
}

type externalSourcesReadInput struct {
	Action     string               `json:"action"`
	Ref        *w.ExternalRef       `json:"external_ref"`
	Binding    w.ExternalBindingID  `json:"binding_id"`
	TargetKind w.ExternalTargetKind `json:"target_kind"`
	TargetID   w.ExternalTargetID   `json:"target_id"`
}

func readExternalSources(ctx context.Context, store SourceStore, raw json.RawMessage) (any, error) {
	var in *externalSourcesReadInput
	if err := jsonv2.Unmarshal(raw, &in, jsonv2.RejectUnknownMembers(true)); err != nil || in == nil {
		return nil, errors.New("invalid external source query")
	}
	var path []w.ExternalRef
	if in.Ref != nil {
		var err error
		path, err = externalbindingadapt.Path(*in.Ref)
		if err != nil {
			return nil, err
		}
		in.Ref = &path[0]
	}
	switch in.Action {
	case "list":
		if in.Binding != "" {
			return nil, errors.New("use inspect to select a binding")
		}
		if in.TargetKind != "" || in.TargetID != "" {
			kind, err := externalbindingadapt.TargetKind(in.TargetKind)
			if err != nil {
				return nil, err
			}
			id, err := externalbindingadapt.TargetID(in.TargetID)
			if err != nil {
				return nil, err
			}
			in.TargetKind, in.TargetID = kind, id
		}
		list, err := store.ListExternalBindings(ctx, in.TargetKind, in.TargetID, "", in.Ref)
		return w.ExternalBindingList{Bindings: list}, err
	case "inspect":
		if len(path) == 0 || in.TargetKind != "" || in.TargetID != "" {
			return nil, errors.New("inspect takes an external source and an optional binding ID")
		}
		resolved, policies, err := resolveExternalSourcePolicy(ctx, store, path, in.Binding)
		if err != nil {
			return nil, err
		}
		lookup, err := store.LookupExternalBindings(ctx, path)
		return struct {
			Path      []w.ExternalRef           `json:"path"`
			Matches   []w.ExternalBindingMatch  `json:"matches"`
			Overrides []w.ExternalScopedPolicy  `json:"overrides"`
			Effective w.ExternalEffectivePolicy `json:"effective"`
		}{lookup.Path, lookup.Matches, policies, resolved}, err
	default:
		return nil, errors.New("action must be list or inspect")
	}
}

type externalSourcesWriteInput struct {
	Action     string               `json:"action"`
	ID         w.ExternalBindingID  `json:"binding_id,omitempty"`
	Ref        *w.ExternalRef       `json:"external_ref,omitempty"`
	TargetKind w.ExternalTargetKind `json:"target_kind,omitempty"`
	TargetID   w.ExternalTargetID   `json:"target_id,omitempty"`
	Policy     *w.ExternalPolicy    `json:"policy,omitempty"`
}

type externalSourceChange struct {
	summary string
	before  any
	apply   func(context.Context) (any, error)
}

func (c *Component) writeExternalSources(ctx context.Context, call w.ToolCall, store externalSourceChangeStore, raw json.RawMessage) (string, error) {
	var in *externalSourcesWriteInput
	if err := jsonv2.Unmarshal(raw, &in, jsonv2.RejectUnknownMembers(true)); err != nil || in == nil {
		return "", errors.New("invalid external source change")
	}
	change, err := c.prepareExternalSourceChange(ctx, store, in)
	if err != nil {
		return "", err
	}
	shown, err := json.Marshal(map[string]any{"change": in, "previous": change.before})
	if err != nil {
		return "", err
	}
	l := c.host.Lang(ctx)
	now := time.Now().UTC()
	card := proto.Interaction{
		ID: "ix_" + randomHex(6), MachineID: call.MachineID, SessionID: call.SessionID,
		Kind: proto.IxPermission, ToolName: WriteTool, Summary: change.summary,
		ToolInput: shown, SessionTitle: "Persona", DecisionClass: proto.DecisionDirection, CreatedAt: now, ExpiresAt: now.Add(c.host.CardWait()),
	}
	deniedText := i18n.T(l, "assistant-external_sources.declined")
	outcome, err := c.host.WaitPreparedCard(ctx, card, approvalops.Operation{
		Denied:  deniedText,
		Durable: buildExternalSourcesDurable(call, in, change.before, card, deniedText),
		Apply: func(ctx context.Context, _ proto.Resolution) (string, error) {
			if !c.ToolCaller(ctx, call.MachineID, call.SessionID) {
				return "", approvalops.ErrStale
			}
			if in.TargetID != "" {
				if err := c.checkExternalTarget(ctx, in.TargetKind, in.TargetID); err != nil {
					return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
				}
			}
			saved, err := change.apply(ctx)
			switch {
			case errors.Is(err, externalsourcestore.ErrChangeStale):
				return "", approvalops.ErrStale
			case errors.Is(err, externalsourcestore.ErrBindingExists), errors.Is(err, db.ErrTodoNotFound):
				return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
			case err != nil:
				return "", err
			}
			text, err := json.Marshal(map[string]any{"saved": saved, "previous": change.before})
			return string(text), err
		},
	})
	return outcome.Text, err
}

func (c *Component) prepareExternalSourceChange(ctx context.Context, store externalSourceChangeStore, in *externalSourcesWriteInput) (externalSourceChange, error) {
	var change externalSourceChange
	l := c.host.Lang(ctx)
	if in.Action == "set_policy" {
		if in.Ref == nil || in.Policy == nil || in.ID != "" || in.TargetKind != "" || in.TargetID != "" {
			return change, errors.New("set_policy takes an external source and a replacement policy")
		}
		path, err := externalbindingadapt.Path(*in.Ref)
		if err != nil {
			return change, err
		}
		policy, err := externalbindingadapt.Policy(*in.Policy)
		if err != nil {
			return change, err
		}
		row := w.ExternalScopedPolicy{ExternalRef: path[0], Policy: policy}
		in.Ref, in.Policy = &row.ExternalRef, &row.Policy
		policies, _, err := store.ExternalSourcePolicies(ctx, path[:1], "")
		if err != nil {
			return change, err
		}
		before := w.ExternalScopedPolicy{ExternalRef: row.ExternalRef}
		if len(policies) != 0 {
			before = policies[0]
		}
		change.summary = i18n.T(l, "assistant-external_sources.set_policy", i18n.Args{"source": i18n.Verbatim(inboxview.WatchApprovalSourceLabel(l, row.ExternalRef))}) +
			externalPolicyApprovalText(l, policy)
		change.before = before
		change.apply = func(ctx context.Context) (any, error) {
			err := store.ChangeExternalSourcePolicy(ctx, row, before.Policy)
			if err == nil {
				c.notifySourcesChanged()
			}
			return row, err
		}
		return change, nil
	}
	switch in.Action {
	case "create_binding", "update_binding":
		if in.Ref == nil || (in.Action == "update_binding") != (in.ID != "") {
			return change, errors.New("create_binding takes a source and target. update_binding also takes the binding ID")
		}
	case "delete_binding":
		if in.ID == "" || in.Ref != nil || in.TargetKind != "" || in.TargetID != "" || in.Policy != nil {
			return change, errors.New("delete_binding takes the binding ID alone")
		}
	default:
		return change, errors.New("unknown external source change")
	}
	var binding w.ExternalBindingInput
	if in.Ref != nil {
		binding = w.ExternalBindingInput{ExternalRef: *in.Ref, TargetKind: in.TargetKind, TargetID: in.TargetID}
		if in.Policy != nil {
			binding.Policy = *in.Policy
		}
		normalized, err := externalbindingadapt.Binding(binding)
		if err != nil {
			return change, err
		}
		binding = normalized
		if err := c.checkExternalTarget(ctx, binding.TargetKind, binding.TargetID); err != nil {
			return change, err
		}
		in.Ref, in.TargetKind, in.TargetID, in.Policy = &binding.ExternalRef, binding.TargetKind, binding.TargetID, &binding.Policy
	}
	var before *w.ExternalBinding
	if in.ID != "" {
		var err error
		_, before, err = store.ExternalSourcePolicies(ctx, []w.ExternalRef{}, in.ID)
		if err != nil {
			return change, err
		}
		if before == nil {
			return change, externalsourcestore.ErrBindingNotFound
		}
		change.before = before
	}
	switch in.Action {
	case "create_binding":
		change.summary = i18n.T(l, "assistant-external_sources.create_binding", i18n.Args{"binding": c.externalBindingLabel(ctx, binding)}) +
			externalPolicyApprovalText(l, binding.Policy)
		change.apply = func(ctx context.Context) (any, error) {
			created, err := store.CreateExternalBinding(ctx, binding)
			if err == nil {
				c.notifySourcesChanged()
			}
			return created, err
		}
	case "update_binding":
		change.summary = i18n.T(l, "assistant-external_sources.update_binding", i18n.Args{
			"before": c.externalBindingLabel(ctx, before.ExternalBindingInput), "after": c.externalBindingLabel(ctx, binding),
		}) + externalPolicyApprovalText(l, binding.Policy)
		change.apply = func(ctx context.Context) (any, error) {
			err := store.ChangeExternalBinding(ctx, *before, &binding)
			if err == nil {
				c.notifySourcesChanged()
			}
			return w.ExternalBinding{ID: in.ID, ExternalBindingInput: binding}, err
		}
	case "delete_binding":
		change.summary = i18n.T(l, "assistant-external_sources.delete_binding", i18n.Args{"binding": c.externalBindingLabel(ctx, before.ExternalBindingInput)})
		change.apply = func(ctx context.Context) (any, error) {
			err := store.ChangeExternalBinding(ctx, *before, nil)
			if err == nil {
				c.notifySourcesChanged()
			}
			return nil, err
		}
	}
	return change, nil
}

func (c *Component) checkExternalTarget(ctx context.Context, kind w.ExternalTargetKind, id w.ExternalTargetID) error {
	if kind == w.ExternalTargetWatch {
		ws, ok := c.host.Store().(WatchStore)
		if !ok {
			return errors.New("external watches are unavailable")
		}
		_, found, err := ws.ExternalWatch(ctx, w.ExternalWatchID(id))
		if err != nil {
			return err
		}
		if !found {
			return externalsourcestore.ErrWatchNotFound
		}
		return nil
	}
	if kind == w.ExternalTargetDirection {
		exists, err := c.DirectionExists(ctx, id)
		if err != nil {
			return err
		}
		if !exists {
			return errNoDirection
		}
		return nil
	}
	if err := c.host.EnsureTodosLoaded(ctx); err != nil {
		return err
	}
	if _, exists := c.host.TodoTitle(string(id)); !exists {
		return db.ErrTodoNotFound
	}
	return nil
}

func (c *Component) externalBindingLabel(ctx context.Context, binding w.ExternalBindingInput) string {
	label := string(binding.TargetID)
	if binding.TargetKind == w.ExternalTargetWatch {
		if ws, ok := c.host.Store().(WatchStore); ok {
			if rule, found, err := ws.ExternalWatch(ctx, w.ExternalWatchID(label)); err == nil && found && rule.Title != "" {
				label = rule.Title
			}
		}
	} else if binding.TargetKind == w.ExternalTargetTodo {
		if title, ok := c.host.TodoTitle(label); ok && title != "" {
			label = title
		}
	} else if name, exists, loaded := c.host.Direction(ctx, label); loaded && exists && name != "" {
		label = name
	}
	return inboxview.WatchApprovalSourceLabel(c.host.Lang(ctx), binding.ExternalRef) + " → " + textfmt.Clip(textfmt.OneLine(label), 120)
}

func externalPolicyApprovalText(l i18n.Lang, p w.ExternalPolicy) string {
	const prefix = "assistant-external_sources."
	var parts []string
	if p.Mode != nil {
		switch *p.Mode {
		case "realtime":
			parts = append(parts, i18n.T(l, prefix+"realtime"))
		case "digest":
			parts = append(parts, i18n.T(l, prefix+"digest"))
		case "on_demand":
			parts = append(parts, i18n.T(l, prefix+"on_demand"))
		case "off":
			parts = append(parts, i18n.T(l, prefix+"off"))
		}
	}
	if p.DigestIntervalMinutes != nil {
		parts = append(parts, i18n.T(l, prefix+"interval", i18n.Args{"minutes": fmt.Sprint(*p.DigestIntervalMinutes)}))
	}
	if p.ActionRole != nil {
		if *p.ActionRole == "fyi" {
			parts = append(parts, i18n.T(l, prefix+"fyi"))
		} else {
			parts = append(parts, i18n.T(l, prefix+"owner"))
		}
	}
	switch {
	case p.NewItemPolicy == nil:
		parts = append(parts, i18n.T(l, prefix+"inherit_new_work"))
	case *p.NewItemPolicy == "auto_todo":
		parts = append(parts, i18n.T(l, prefix+"auto_todo"))
	default:
		parts = append(parts, i18n.T(l, prefix+"ask_owner"))
	}
	if p.SilentRoute != nil {
		if bool(*p.SilentRoute) {
			parts = append(parts, i18n.T(l, prefix+"silent_route_on"))
		} else {
			parts = append(parts, i18n.T(l, prefix+"silent_route_off"))
		}
	}
	if p.Priority != nil {
		parts = append(parts, i18n.T(l, prefix+"priority", i18n.Args{"priority": fmt.Sprint(*p.Priority)}))
	}
	if p.TargetConversation != nil {
		parts = append(parts, i18n.T(l, prefix+"target_conversation", i18n.Args{
			"machine": string(p.TargetConversation.MachineID),
			"session": string(p.TargetConversation.SessionID),
		}))
	}
	switch {
	case p.PreFilter == nil:
		parts = append(parts, i18n.T(l, prefix+"pre_filter_inherit"))
	default:
		if filterText := externalPreFilterSummary(l, p.PreFilter); filterText != "" {
			parts = append(parts, i18n.T(l, prefix+"pre_filter", i18n.Args{"filter": i18n.Verbatim(filterText)}))
		} else {
			parts = append(parts, i18n.T(l, prefix+"pre_filter_clear"))
		}
	}
	return "\n\n" + strings.Join(parts, " ")
}

func externalPreFilterSummary(l i18n.Lang, f *w.ExternalPreFilter) string {
	if f == nil {
		return ""
	}
	var bits []string
	appendRegexes := func(key string, terms []string) {
		if len(terms) == 0 {
			return
		}
		quoted := make([]string, len(terms))
		for i, term := range terms {
			quoted[i] = strconv.Quote(term)
		}
		label := i18n.T(l, "assistant-external_watches."+key, i18n.Args{"value": i18n.Verbatim(strings.Join(quoted, ", "))})
		bits = append(bits, strings.TrimRight(label, ".。"))
	}
	appendRegexes("filter_content_regexes", f.ContentRegexes)
	appendRegexes("filter_url_regexes", f.URLRegexes)
	if len(f.Kinds) > 0 {
		ks := make([]string, len(f.Kinds))
		for i, k := range f.Kinds {
			ks[i] = string(k)
		}
		bits = append(bits, "kinds="+strings.Join(ks, ","))
	}
	if len(f.ChatKinds) > 0 {
		ks := make([]string, len(f.ChatKinds))
		for i, k := range f.ChatKinds {
			ks[i] = string(k)
		}
		bits = append(bits, "chat_kinds="+strings.Join(ks, ","))
	}
	if f.AtMe != nil {
		bits = append(bits, fmt.Sprintf("at_me=%t", bool(*f.AtMe)))
	}
	if len(f.Senders) > 0 {
		bits = append(bits, "senders="+strings.Join(f.Senders, ","))
	}
	if len(f.Keywords) > 0 {
		bits = append(bits, "keywords="+strings.Join(f.Keywords, ","))
	}
	if len(f.Mentions) > 0 {
		ms := make([]string, len(f.Mentions))
		for i, m := range f.Mentions {
			ms[i] = string(m)
		}
		bits = append(bits, "mentions="+strings.Join(ms, ","))
	}
	if f.Exclude != nil {
		appendRegexes("exclude_content_regexes", f.Exclude.ContentRegexes)
		appendRegexes("exclude_url_regexes", f.Exclude.URLRegexes)
		var ex []string
		if len(f.Exclude.ChatKinds) > 0 {
			ks := make([]string, len(f.Exclude.ChatKinds))
			for i, k := range f.Exclude.ChatKinds {
				ks[i] = string(k)
			}
			ex = append(ex, "chat_kinds="+strings.Join(ks, ","))
		}
		if f.Exclude.AtMe != nil {
			ex = append(ex, fmt.Sprintf("at_me=%t", bool(*f.Exclude.AtMe)))
		}
		if len(f.Exclude.Senders) > 0 {
			ex = append(ex, "senders="+strings.Join(f.Exclude.Senders, ","))
		}
		if len(f.Exclude.Keywords) > 0 {
			ex = append(ex, "keywords="+strings.Join(f.Exclude.Keywords, ","))
		}
		if len(ex) > 0 {
			bits = append(bits, "exclude("+strings.Join(ex, "; ")+")")
		}
	}
	return strings.Join(bits, "; ")
}
