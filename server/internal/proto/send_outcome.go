package proto

// SendOutcome is what became of a message sent under one id, in the words of its receipt's `delivered`.
type SendOutcome string

const (
	SendWritten  SendOutcome = "yes"     // it went in
	SendQueued   SendOutcome = "queued"  // its computer has it, not read yet, and puts it in by itself
	SendKept     SendOutcome = "later"   // nothing went in: its manager keeps it and sends it by itself
	SendRunning  SendOutcome = "pending" // a send of it still runs
	SendNotTaken SendOutcome = "none"    // nothing went in and nobody sends it by itself: it may go again, under its id
	SendInDoubt  SendOutcome = "unknown" // it may have gone in: it is looked for, never sent again
)

// String returns the outcome as it is on the wire.
func (o SendOutcome) String() string { return string(o) }

// EchoQueue is where a message stands that its computer took and queued (the `queue` of a session.echo); all but held end it.
type EchoQueue string

const (
	EchoQueueHeld    EchoQueue = "held"    // it waits on its computer for the running turn to end
	EchoQueueLost    EchoQueue = "lost"    // the node lost hold of it: it may have gone in, or still do
	EchoQueueDropped EchoQueue = "dropped" // the node let go of it, and it did not go in
	EchoQueueHanded  EchoQueue = "handed"  // the Agent took it, alone or with others as one message
	EchoQueuePassed  EchoQueue = "passed"  // it went on to the Agent's own queue, where it can still be taken back
)

// String returns the state as it is on the wire.
func (q EchoQueue) String() string { return string(q) }

// SendEvidence is all that is known of a message: what its transcript, its computer and its send say.
type SendEvidence struct {
	Written bool        // its line is in the transcript
	Running bool        // a send of it has not ended
	Queue   EchoQueue   // where its computer says it stands; "" when it says nothing
	Answer  SendOutcome // what its send was answered; "" when nobody answered
	Absent  bool        // the transcript was read back to its first try, after giving a late line time, and it is not there
}

// Outcome is the one place that says whether a message was delivered: the hub's receipts, which the apps show, and the
// manager's relays go by it. What was seen of the message itself goes before what its send was answered, and not having
// been able to look is no evidence: only SendNotTaken lets it be sent again.
func (e SendEvidence) Outcome() SendOutcome {
	switch {
	case e.Written || e.Queue == EchoQueueHanded:
		return SendWritten
	case e.Running:
		return SendRunning
	case e.Queue == EchoQueueDropped:
		return SendNotTaken
	case e.Queue == EchoQueueHeld || e.Queue == EchoQueuePassed:
		return SendQueued
	case e.Queue == EchoQueueLost: // its send was answered before: that it was taken says nothing any more
	case e.Answer != "" && e.Answer != SendInDoubt:
		return e.Answer
	}
	if e.Absent {
		return SendNotTaken
	}
	return SendInDoubt
}
