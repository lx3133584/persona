package assistantwire

// LeaderGuard rides on the messages into a direction lead's conversation (leader_guard): from which hands-on tool call
// of one turn the node reminds the lead to delegate, and from which it refuses more. 0 leaves that step out. A message
// without it ends the guard on its conversation.
type LeaderGuard struct {
	Direction string `json:"direction"`      // the lead conversation the direction is registered under
	Name      string `json:"name,omitempty"` // what the owner calls the direction
	RemindAt  int    `json:"remind_at,omitempty"`
	RefuseAt  int    `json:"refuse_at,omitempty"`
	// ByOwner: the message is the owner's own, as the hub's sign-in or a channel's proved it.
	ByOwner bool `json:"by_owner,omitempty"`
}
