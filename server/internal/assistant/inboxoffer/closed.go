package inboxoffer

import "github.com/nwverse/persona/server/internal/domainkit/defect"

// Channel is how a reply to an item goes back to its source: through a connector that takes replies, a connector that
// takes none (a CI run), a chat, document or post through the extension that took Lark over, a mail, or no way at all
// (the assistant's own rows, items from before Lark moved to its extension). The zero Channel is no channel; only its
// constructors make one, and every method raises a defect on it.
type Channel struct{ channel uint8 }

// ChannelConnector is a connector thread whose connector takes replies.
func ChannelConnector() Channel { return Channel{channel: 1} }

// ChannelClosed is a connector thread whose connector takes no reply.
func ChannelClosed() Channel { return Channel{channel: 2} }

// ChannelChat is a chat, a document or a post, answered through the extension that took Lark over.
func ChannelChat() Channel { return Channel{channel: 3} }

// ChannelMail is a mail, answered as a reply from the account that got it.
func ChannelMail() Channel { return Channel{channel: 4} }

// ChannelNone is an item with no way back to a source.
func ChannelNone() Channel { return Channel{channel: 5} }

// ChannelVisitor is told which channel it is.
type ChannelVisitor interface {
	VisitConnector()
	VisitClosed()
	VisitChat()
	VisitMail()
	VisitNone()
}

// Accept tells v which channel it is; the zero Channel is a defect.
func (c Channel) Accept(v ChannelVisitor) {
	switch c.channel {
	case 1:
		v.VisitConnector()
	case 2:
		v.VisitClosed()
	case 3:
		v.VisitChat()
	case 4:
		v.VisitMail()
	case 5:
		v.VisitNone()
	default:
		defect.Raise("inboxoffer.Channel.Accept", "the zero Channel")
	}
}

// Answers says whether a reply typed here goes out through c. A done item keeps its answer: a reply from one still
// goes out.
func (c Channel) Answers() bool {
	if c.channel == 0 {
		defect.Raise("inboxoffer.Channel.Answers", "the zero Channel")
	}
	return c == ChannelConnector() || c == ChannelChat() || c == ChannelMail()
}

// Kind is what a suggestion proposes: a reply to send, an Agent to start, a hand-off to an existing conversation, a
// conclusion to read, a to-do to add, or a kind this manager does not know. The zero Kind is no kind; only its
// constructors make one, and every method raises a defect on it.
type Kind struct{ kind uint8 }

// KindReply is one message to send.
func KindReply() Kind { return Kind{kind: 1} }

// KindAgent is an instruction for a new Agent.
func KindAgent() Kind { return Kind{kind: 2} }

// KindHandoff is a hand-off to an existing conversation.
func KindHandoff() Kind { return Kind{kind: 3} }

// KindConclusion is a conclusion: nothing to do but read it.
func KindConclusion() Kind { return Kind{kind: 4} }

// KindTodo is a to-do to add, its title and due on the card.
func KindTodo() Kind { return Kind{kind: 5} }

// KindOther is a kind this manager does not know.
func KindOther() Kind { return Kind{kind: 6} }

// KindVisitor is told which kind it is.
type KindVisitor interface {
	VisitReply()
	VisitAgent()
	VisitHandoff()
	VisitConclusion()
	VisitTodo()
	VisitOther()
}

// Accept tells v which kind it is; the zero Kind is a defect.
func (k Kind) Accept(v KindVisitor) {
	switch k.kind {
	case 1:
		v.VisitReply()
	case 2:
		v.VisitAgent()
	case 3:
		v.VisitHandoff()
	case 4:
		v.VisitConclusion()
	case 5:
		v.VisitTodo()
	case 6:
		v.VisitOther()
	default:
		defect.Raise("inboxoffer.Kind.Accept", "the zero Kind")
	}
}

// Hand is who carries out a confirmed suggestion: the manager executes it, or it goes back to the conversation that
// wrote it (a handback), which does it. The zero Hand is no hand; only its constructors make one, and every method
// raises a defect on it.
type Hand struct{ hand uint8 }

// HandExecute is a suggestion the manager carries out once it is confirmed.
func HandExecute() Hand { return Hand{hand: 1} }

// HandBack is a suggestion handed back to its conversation once it is confirmed.
func HandBack() Hand { return Hand{hand: 2} }

// HandVisitor is told which hand it is.
type HandVisitor interface {
	VisitExecute()
	VisitBack()
}

// Accept tells v which hand it is; the zero Hand is a defect.
func (h Hand) Accept(v HandVisitor) {
	switch h.hand {
	case 1:
		v.VisitExecute()
	case 2:
		v.VisitBack()
	default:
		defect.Raise("inboxoffer.Hand.Accept", "the zero Hand")
	}
}

// Preset is a one-tap hand-off ask: summarize it and suggest a reply, look into its background, or handle it (asking
// before any reply). The zero Preset is no preset; only its constructors make one, and every method raises a defect on
// it.
type Preset struct{ preset uint8 }

// PresetSummarize asks for a summary, what to do, and a suggested reply.
func PresetSummarize() Preset { return Preset{preset: 1} }

// PresetBackground asks to look into the background first, then report.
func PresetBackground() Preset { return Preset{preset: 2} }

// PresetHandle asks to handle it, asking the user before any reply goes out.
func PresetHandle() Preset { return Preset{preset: 3} }

// PresetVisitor is told which preset it is.
type PresetVisitor interface {
	VisitSummarize()
	VisitBackground()
	VisitHandle()
}

// Accept tells v which preset it is; the zero Preset is a defect.
func (p Preset) Accept(v PresetVisitor) {
	switch p.preset {
	case 1:
		v.VisitSummarize()
	case 2:
		v.VisitBackground()
	case 3:
		v.VisitHandle()
	default:
		defect.Raise("inboxoffer.Preset.Accept", "the zero Preset")
	}
}

// Reach is whether an Agent can be reached now: live on a computer that is online, not running (offline), or on a
// computer that is offline. The zero Reach is no reach; only its constructors make one, and every method raises a
// defect on it.
type Reach struct{ reach uint8 }

// ReachLive is an Agent that runs on a computer that is online.
func ReachLive() Reach { return Reach{reach: 1} }

// ReachOffline is an Agent that does not run now.
func ReachOffline() Reach { return Reach{reach: 2} }

// ReachAway is an Agent whose computer is offline.
func ReachAway() Reach { return Reach{reach: 3} }

// ReachVisitor is told which reach it is.
type ReachVisitor interface {
	VisitLive()
	VisitOffline()
	VisitAway()
}

// Accept tells v which reach it is; the zero Reach is a defect.
func (r Reach) Accept(v ReachVisitor) {
	switch r.reach {
	case 1:
		v.VisitLive()
	case 2:
		v.VisitOffline()
	case 3:
		v.VisitAway()
	default:
		defect.Raise("inboxoffer.Reach.Accept", "the zero Reach")
	}
}

// Standing is what a session is to a hand-off: an Agent that takes messages, an Agent that takes none (a stopped
// runtime's, read only), an assistant conversation (the main chat and its kin are reached another way), or a session
// archived or deleted. The zero Standing is no standing; only its constructors make one, and every method raises a
// defect on it.
type Standing struct{ standing uint8 }

// StandingAgent is an Agent that takes messages.
func StandingAgent() Standing { return Standing{standing: 1} }

// StandingReadOnly is an Agent that takes no message.
func StandingReadOnly() Standing { return Standing{standing: 2} }

// StandingConversation is one of the assistant's conversations.
func StandingConversation() Standing { return Standing{standing: 3} }

// StandingArchived is a session archived or deleted.
func StandingArchived() Standing { return Standing{standing: 4} }

// StandingVisitor is told which standing it is.
type StandingVisitor interface {
	VisitTakingAgent()
	VisitReadOnly()
	VisitConversation()
	VisitArchived()
}

// Accept tells v which standing it is; the zero Standing is a defect.
func (s Standing) Accept(v StandingVisitor) {
	switch s.standing {
	case 1:
		v.VisitTakingAgent()
	case 2:
		v.VisitReadOnly()
	case 3:
		v.VisitConversation()
	case 4:
		v.VisitArchived()
	default:
		defect.Raise("inboxoffer.Standing.Accept", "the zero Standing")
	}
}
