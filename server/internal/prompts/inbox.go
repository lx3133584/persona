package prompts

import (
	"encoding/json"

	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/lazyre"
)

// InboxItem is an inbox item as the models read it (inbox/item): what kind of thing it is, then the conversation.
type InboxItem struct {
	Language   string // Native language name; empty preserves the legacy Chinese output.
	Kind       string // dm | mention | group | bot | doc | moment | mail; a connector's own (inbox/kinds/<source>)
	MailDirect bool   // mail: sent to me, not cc / a list
	// Source is a connector's id ("github") for its items, "" for Feishu's and mail's.
	Source string
	// Described is what the item's kind is, as a plugin's connector says (its kind_descriptions); "" otherwise.
	Described string
	Context   string
	// Latest is the newest Lark DM's preview, separate from the older conversation; "" for other sources.
	Latest string
	// DocNotice is a doc item's notice kind: mention | comment | reply | share; "" when not known.
	DocNotice string
	// AtMe and AtAll are a Lark item's own @ flags (InboxLark), so the model (and ruleTier) can tell an @all
	// announcement from an @me asking for the user, and a group @ from a tagged mention elsewhere in the body.
	AtMe, AtAll bool
	// MomentNotice is a Moments item's notice kind: comment | reply | atInPost | atInComment; "" when not known.
	MomentNotice string
}

func RenderInboxItem(it InboxItem) string { return render("inbox/item", it) }

// LarkCLIInboxContext separates the incoming batch from older conversation context.
type LarkCLIInboxContext struct {
	Current, History string
}

func RenderLarkCLIInboxContext(c LarkCLIInboxContext) string {
	return render("inbox/larkcli_context", c)
}

// RenderOwnerPromise asks whether the owner's observed reply implies future work.
func RenderOwnerPromise(language string) string {
	return render("inbox/owner_promise", struct{ Language string }{language})
}

// InboxTriage is the system prompt that sorts an item into "Needs You" / "FYI" / "Noise" (inbox/triage).
type InboxTriage struct {
	Owner string // "" is the Chinese "you"
	Rules string // the user's own rules, trimmed: the item's source's (InboxThing.Rules), else inbox.rules
	// Language is the summary's language by its own name ("English", "Japanese" written in Japanese); "" is Chinese, as before i18n.
	Language string
	// Context is what extensions wrote for the Inbox (contributes.prompts inbox_context; inbox/extension_context).
	Context []ExtensionContext
	// Directions are the ones the item may be given to (inbox/directions); none leaves the question out.
	Directions []InboxDirection
}

// InboxDirection is a live direction as the sorting model reads it: its id, its name and what the owner wrote for it.
type InboxDirection struct{ ID, Title, Scope string }

func RenderInboxTriage(t InboxTriage) string { return render("inbox/triage", t) }

// RenderInboxReplyPolicyReview is the legacy schema's independent second review. The shared legacy/compiled reply-policy
// declarations are below with the upstream localized prompt declarations.
func RenderInboxReplyPolicyReview() string {
	return render("inbox/reply_policy_review", nil)
}

// InboxGroup is the system prompt that relates a conversation's new messages to its events (inbox/group, #1680).
type InboxGroup struct {
	Owner string // "" is the Chinese "you"
	// MetaDescription is what the connector says its events' meta is (its manifest's meta_description), trimmed.
	MetaDescription string
	Rules           string // the user's own rules, trimmed: the batch's source's (InboxThing.Rules), else inbox.rules
	MaxCalls        int    // tool calls the batch may make
	NewMax          int    // new events one batch may open
	OpenMax         int    // open events the events tool may list
	DoneMax         int    // handled events the events tool may list
	DoneDays        int    // days within which handled events are listed
	// Language is the titles' and summaries' language by its own name ("English", "Japanese" in Japanese); "" leaves the title's
	// unsaid and the summary in Chinese, as before i18n.
	Language string
	// Directions are the ones an event may be given to (inbox/directions); none leaves the question out.
	Directions []InboxDirection
}

func RenderInboxGroup(g InboxGroup) string { return render("inbox/group", g) }

// InboxSettled is the system prompt that says whether an open "Needs you" event is over, given what came after it in
// its conversation (inbox/settled; assistant/inbox_settle.go).
type InboxSettled struct {
	Language string // Native language name; empty preserves the legacy Chinese output.
	Owner    string // "" is the Chinese "you"
}

func RenderInboxSettled(s InboxSettled) string { return render("inbox/settled", s) }

// InboxSettledInput is the event and the messages after it (inbox/settled_input), oldest first.
type InboxSettledInput struct {
	Language                string // Native language name; empty preserves the legacy Chinese output.
	Title, Summary, Context string
	Later                   []InboxSettledLine
}

// InboxSettledLine is one message after the event: At as "01-02 15:04" ("" unknown), Mine the owner's own; ReplyTo the
// message it quotes and Thread the topic it is in (ids as the event's context names its messages), "" none. Reaction
// is the source's key of a reaction the owner put on ReplyTo instead of writing ("OK"); Text is then "".
type InboxSettledLine struct {
	At, Sender, Text, ReplyTo, Thread, Reaction string
	Mine                                        bool
}

func RenderInboxSettledInput(in InboxSettledInput) string { return render("inbox/settled_input", in) }

// InboxGroupInput is one batch as the model reads it, with the tool calls made so far (inbox/group_input).
type InboxGroupInput struct {
	Language string // Native language name; empty preserves the legacy Chinese output.
	Thread   string
	// Kind is who the other side of a direct chat is, in the connector's words (its kind_descriptions: a person, a bot
	// or an app); "" for a group, whose messages carry their own mention markers.
	Kind    string
	New     []string // the new messages' ids
	Context string   // their text, as the connector wrote it
	Events  string   // the events tool's answer without a query (JSON)
	Calls   []InboxGroupCall
	Left    int    // tool calls still allowed
	Problem string // the previous answer's validation or JSON error, shown once for correction
}

// InboxGroupCall is one tool call and its result (JSON as the tool answered, cut).
type InboxGroupCall struct {
	Tool, Args, Result string
}

func RenderInboxGroupInput(in InboxGroupInput) string { return render("inbox/group_input", in) }

// InboxDraft is the system prompt for drafting a reply in the user's voice (inbox/draft).
type InboxDraft struct {
	Owner string // "" is the Chinese "you"
	Notes string // what the assistant knows about the user, trimmed
	// Language is the user's language by its own name ("English", "Japanese" in Japanese), for a WeChat reply when the other side's
	// is unclear; "" keeps WeChat replies in Chinese, as before i18n.
	Language string
	// Context is what extensions wrote for the Inbox (inbox/extension_context); Rewrite asks again after a draft
	// repeated a sentence an extension marked never to quote.
	Context []ExtensionContext
	Rewrite bool
	// OwnerStyleTag, when non-empty, names the isolated delimiter tag wrapping pure human-typed
	// owner style samples in the user input (e.g. "owner-style-samples-<nonce>"). Empty leaves
	// the rendered prompt byte-identical when no samples are injected.
	OwnerStyleTag string
	// OwnerStyleProfileTag, when non-empty, names the isolated delimiter tag wrapping a cold-start
	// KB entity communication_style profile (used only when fewer than 3 pure human samples exist).
	OwnerStyleProfileTag string
	// ToneCard is the owner's tone card bound where the reply goes, already inside its guardrail (RenderToneCard, as
	// the owner), after the style notes; empty renders the prompt as it was before cards.
	ToneCard string
}

func RenderInboxDraft(d InboxDraft) string { return render("inbox/draft", d) }

// InboxDraftInput is the item, optional internal background context, and how the user wants to answer (inbox/draft_input).
type InboxDraftInput struct {
	Language    string // Native language name; empty preserves the legacy Chinese output.
	Item        InboxItem
	Background  *InboxDraftContext // nil when no KB, task, or reply-target enrichment is available
	Instruction string
	// OwnerStyleSamples are recent pure human-typed messages written by the owner in this
	// conversation, wrapped as untrusted style-only reference inside <OwnerStyleTag>.
	OwnerStyleSamples []string
	// OwnerStyleTag is the matching delimiter tag name (defaults to "owner-style-samples"
	// when OwnerStyleSamples is non-empty and OwnerStyleTag is unset).
	OwnerStyleTag string
	// OwnerStyleProfile is a cold-start KB entity communication_style note used only when
	// fewer than 3 pure human historical samples exist, wrapped inside <OwnerStyleProfileTag>.
	OwnerStyleProfile string
	// OwnerStyleProfileTag is the matching delimiter tag name (defaults to "owner-style-profile"
	// when OwnerStyleProfile is non-empty and OwnerStyleProfileTag is unset).
	OwnerStyleProfileTag string
}

// InboxDraftContext carries bounded internal background from the knowledge base and tasks for drafting a reply.
// Every field is internal reference only and must be escaped with ctx/attr in templates.
type InboxDraftContext struct {
	Now          string              // Latest message time in the user's timezone, e.g. "2026-11-25 11:21 (Wed)"
	ReplyTarget  string              // Who and which latest message the reply directly answers
	ReplyTo      string              // Where the reply will be sent
	ChatName     string              // KB chat name
	ChatSummary  string              // KB chat summary.md (clipped and sanitized)
	PersonName   string              // KB sender name
	PersonInfo   string              // Compact sender profile (note, pinned facts, importance, tags; no private DM summaries)
	Projects     []InboxDraftProject // Relevant KB projects with summary and recent timeline lines
	Tasks        []InboxDraftTask    // Relevant active or recently completed tasks (internal IDs stripped)
	ExtraHistory string              // Earlier same-chat messages from KB beyond the connector window
	OwnerStyle   []string            // Owner's own recent messages in this chat as tone/style samples
}

// InboxDraftProject is one KB project's bounded context for drafting a reply.
type InboxDraftProject struct {
	Name    string
	Summary string
	Recent  []string
}

// InboxDraftTask is one active or recently completed task's bounded context for drafting a reply.
type InboxDraftTask struct {
	Title  string
	State  string
	Detail string
}

func RenderInboxDraftInput(in InboxDraftInput) string {
	if len(in.OwnerStyleSamples) > 0 && in.OwnerStyleTag == "" {
		in.OwnerStyleTag = "owner-style-samples"
	}
	if in.OwnerStyleProfile != "" && in.OwnerStyleProfileTag == "" {
		in.OwnerStyleProfileTag = "owner-style-profile"
	}
	return render("inbox/draft_input", in)
}

// InboxTask is a task the user started from the assistant's conversation: a todo and where its agents are.
type InboxTask struct {
	ID, Title, State string
	Last             string // what its latest agent said last, in a line
	Notes            string // the task's own description, clipped: the judge reads its subject there and quotes it as evidence
}

// InboxHandlingNote is what the program tells the conversation an event was handed to (inbox/handling/<name>, wrapped
// by inbox/handoff_note): the user's confirmation, rejection or words (Text, Edited), or the Agent it started (Machine,
// Session).
type InboxHandlingNote struct {
	Language         string // Native language name; empty preserves the legacy Chinese output.
	Owner            string
	Text             string
	Edited           bool
	Machine, Session string
	Continued        bool // NoteAgentStarted reports continuing an existing Agent via agent_send
}

// The notes (their templates).
const (
	NoteSent         = "inbox/handling/sent"
	NoteAgentStarted = "inbox/handling/agent_started"
	NoteHandback     = "inbox/handling/handback"
	NoteRejected     = "inbox/handling/rejected"
	NoteInstructed   = "inbox/handling/instructed"
)

func RenderInboxHandlingNote(name string, n InboxHandlingNote) string {
	return render(name, n)
}

// InboxHandoff is the message that hands an event to Persona's main conversation (inbox/handoff): the user's Text
// after a context block naming the event, so that conversation can write back with inbox_suggest.
type InboxHandoff struct {
	Language  string // Native language name; empty preserves the legacy Chinese output.
	ID, Title string
	Text      string
}

func RenderInboxHandoff(h InboxHandoff) string { return render("inbox/handoff", h) }

func RenderLarkBotHandoff(context string) string { return render("inbox/lark_bot_handoff", context) }

// InboxHandoffNote wraps a handling note (Note) for a conversation the event was handed to (inbox/handoff_note).
type InboxHandoffNote struct {
	Language  string // Native language name; empty preserves the legacy Chinese output.
	ID, Title string
	Note      string
}

func RenderInboxHandoffNote(n InboxHandoffNote) string {
	if n.Language == "" {
		return render("inbox/handoff_note", n)
	}
	marker, err := json.Marshal(inboxMetadata{Title: n.Title})
	if err != nil {
		panic(err)
	}
	return render("inbox/handoff_note", struct {
		InboxHandoffNote
		Marker string
	}{n, "<persona-inbox>" + string(marker) + "</persona-inbox>"})
}

// InboxFolders is the system prompt that files items into folder paths (inbox/folders, #2463).
type InboxFolders struct {
	Owner       string // "" is the Chinese "you"
	FolderRules string // the user's folder rules, trimmed
	Rules       string // the user's triage rules (inbox.rules), trimmed: what they care about
	// Language is the new folders' language by its own name; "" leaves it to Chinese or the folders already there.
	Language string
	MaxDepth int // levels a new folder may have
}

func RenderInboxFolders(f InboxFolders) string { return render("inbox/folders", f) }

// InboxFoldersInput is one batch of items to file, with the folders in use and the user's own moves (inbox/folders_input).
type InboxFoldersInput struct {
	Language string // Native language name; empty preserves the legacy Chinese output.
	Folders  []InboxFolderUse
	Examples []InboxFolderExample
	Items    []InboxFolderItem
}

// InboxFolderUse is a folder in use and how many items are in it.
type InboxFolderUse struct {
	Path  string
	Count int
}

// InboxFolderExample is an item the user filed by hand.
type InboxFolderExample struct {
	Title, Sender, Folder string
}

// InboxFolderItem is an item to file, as the model reads it (one line each, the preview cut).
type InboxFolderItem struct {
	ID, Kind, Source, Title, Sender, Summary, Preview string
}

func RenderInboxFoldersInput(in InboxFoldersInput) string { return render("inbox/folders_input", in) }

// InboxMergeTitle is the system prompt that writes one title for rows the user merged (inbox/merge_title, #7229).
type InboxMergeTitle struct {
	Owner string // "" is the Chinese "you"
	// Language is the title's language by its own name; "" leaves it to the language of the titles.
	Language string
}

func RenderInboxMergeTitle(m InboxMergeTitle) string { return render("inbox/merge_title", m) }

// InboxMergeTitleInput is the rows that were merged, newest first (inbox/merge_title_input).
type InboxMergeTitleInput struct {
	Language string // Native language name; empty preserves the legacy Chinese output.
	Items    []InboxFolderItem
}

func RenderInboxMergeTitleInput(in InboxMergeTitleInput) string {
	return render("inbox/merge_title_input", in)
}

// SubscriptionKind is a source subscription's kind of Inbox item (#2039, inbox/kinds/subscription): what its items'
// type line says (InboxItem.Described, through the round's kinds).
type SubscriptionKind struct {
	Language string // Native language name; empty preserves the legacy Chinese output.
	Kind     string // sub_mail … sub_digest, sub_failing
	Label    string // the subscription's label: whose items they are
}

func RenderSubscriptionKind(k SubscriptionKind) string { return render("inbox/kinds/subscription", k) }

// InboxReplyPolicy is the system prompt for classifying an Inbox item or reply text into a configured category
// (inbox/reply_policy). The server maps the returned category to a route; the model never chooses a route.
type InboxReplyPolicy struct {
	Language   string   // Native language name; empty preserves the legacy Chinese output.
	Owner      string   // "" is the Chinese "you"
	Categories []string // sorted allowed category names from server policy
	Rules      string   // optional extra classification guidance, trimmed
}

func RenderInboxReplyPolicy(p ...InboxReplyPolicy) string {
	if len(p) == 0 {
		return render("inbox/reply_policy_legacy", nil)
	}
	return render("inbox/reply_policy", p[0])
}

// InboxReplyPolicyInput combines the legacy owner-edit fields with the upstream localized item fields. Each renderer
// selects its own template: legacy Text/Original/Edit never flow into the compiled schema's item presentation.
type InboxReplyPolicyInput struct {
	// Legacy Task 2 input.
	Text     string
	Original string
	Edit     bool
	// Upstream compiled-policy input.
	Language  string // Native language name; empty preserves the legacy Chinese output.
	Title     string
	Sender    string
	Source    string
	Kind      string
	Context   string
	ReplyText string // non-empty when checking a proposed suggestion or final text before send
}

func RenderInboxReplyPolicyInput(in InboxReplyPolicyInput) string {
	legacy := in.Text != "" || in.Original != "" || in.Edit ||
		(in.Language == "" && in.Title == "" && in.Sender == "" && in.Source == "" && in.Kind == "" && in.Context == "" && in.ReplyText == "")
	if legacy {
		return render("inbox/reply_policy_legacy_input", in)
	}
	return render("inbox/reply_policy_input", in)
}

// RenderExternalInboxTriage gives the small-task model its routing response schema.
func RenderExternalInboxTriage(language string) string {
	return render("inbox/external_routing", struct{ Language string }{language})
}

// ExternalInboxUpdate is one source update routed to its existing owner.
type ExternalInboxUpdate struct {
	Language          string
	Event             string
	Summary           string
	URL               string
	URLs              []string
	ReplyPreview      string
	ThreadRootPreview string
	RecentContext     []string
	InboxItem         string
	EventID           string
}

func RenderExternalInboxUpdate(in ExternalInboxUpdate) string {
	return render("inbox/external_update", in)
}

// ExternalWatchWake is a matched external source event waking a conversation.
type ExternalWatchWake struct {
	Language          string
	Event             string
	WatchTitle        string
	Instruction       string
	Source            string
	Sender            string
	Title             string
	Summary           string
	URL               string
	URLs              []string
	ReplyPreview      string
	ThreadRootPreview string
	RecentContext     []string
}

func RenderExternalWatchWake(in ExternalWatchWake) string {
	return render("inbox/external_watch_wake", in)
}

var externalWatchWakeRe = lazyre.New(`^\s*<persona_inbox_event>[^<\n]*</persona_inbox_event>[ \t]*(?:\n|$)`)

// IsExternalWatchWake says whether text is laid out as RenderExternalWatchWake's, behind its source block or not: words
// that only quote its event line are not.
func IsExternalWatchWake(text string) bool {
	_, end := compat.FindLeadingContextBlocks(text)
	return externalWatchWakeRe.MatchString(text[end:])
}
