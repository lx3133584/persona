package devices

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// itemsNode is a computer whose conversation reads wait until the test answers them, unless healthy.
type itemsNode struct {
	m  *Machine
	mu sync.Mutex
	// healthy: session.items is answered at once; refusal: refused at once with it.
	healthy bool
	refusal *rpc.Error
	reads   int
	others  []string
	came    chan chan struct{} // each read that waits, with what answers it
}

func (n *itemsNode) set(healthy bool, refusal *rpc.Error) {
	n.mu.Lock()
	n.healthy, n.refusal = healthy, refusal
	n.mu.Unlock()
}

// got is how many conversation reads reached the computer.
func (n *itemsNode) got() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.reads
}

func (n *itemsNode) answer(ctx context.Context, method string, _ json.RawMessage) (any, error) {
	page := map[string]any{"items": []any{}, "history": "h1", "to_seq": 7}
	n.mu.Lock()
	if method != "session.items" {
		n.others = append(n.others, method)
		n.mu.Unlock()
		return map[string]any{}, nil
	}
	n.reads++
	healthy, refusal := n.healthy, n.refusal
	n.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	if healthy {
		return page, nil
	}
	reply := make(chan struct{})
	n.came <- reply
	select {
	case <-reply:
		return page, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// connect puts the computer on a new connection.
func (n *itemsNode) connect(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h2nR, h2nW := io.Pipe()
	n2hR, n2hW := io.Pipe()
	hubSide, nodeSide := rpc.New("h", h2nW), rpc.New("n", n2hW)
	nodeSide.OnRequest = n.answer
	go func() { _ = hubSide.Serve(ctx, n2hR) }()
	go func() { _ = nodeSide.Serve(ctx, h2nR) }()
	t.Cleanup(func() { cancel(); _ = h2nW.Close(); _ = n2hW.Close() })
	n.m.mu.Lock()
	n.m.peer, n.m.online = hubSide, true
	n.m.info = proto.NodeInfo{OS: "linux", Version: "test", Protocol: nodeproto.Version, Capabilities: nodeproto.Announced}
	n.m.mu.Unlock()
}

type itemsRig struct {
	t       *testing.T
	d       *Devices
	log     *logLines
	box, by *itemsNode // the computer that stops answering, and the one next to it
}

// onItemsRig runs f in a bubble whose clock moves only while everything waits, over real calls between real peers.
func onItemsRig(t *testing.T, f func(t *testing.T, r *itemsRig)) {
	synctest.Test(t, func(t *testing.T) {
		r := &itemsRig{t: t, d: newTestDevices(t), log: &logLines{}}
		r.d.logf = r.log.logf
		add := func(id, name string) *itemsNode {
			n := &itemsNode{m: newMachine(r.d, MachineConfig{ID: id, Name: name}), came: make(chan chan struct{}, 64)}
			n.connect(t)
			r.d.addEntry(n.m)
			return n
		}
		r.box, r.by = add("box", "Box"), add("by", "By")
		r.by.set(true, nil)
		f(t, r)
	})
}

// pass moves the bubble's clock on by d.
func pass(d time.Duration) {
	time.Sleep(d) // sleep-ok: the fake clock of the synctest bubble
}

const (
	web   = devicewire.ReadSourceWeb
	phone = devicewire.ReadSourcePhone
	hsync = devicewire.ReadSourceSync
	agent = devicewire.ReadSourceOther
)

// ask reads conversation sid of n the way source does: relayed for the hub's clients, or the manager's own call.
func (r *itemsRig) ask(ctx context.Context, n *itemsNode, source devicewire.ReadSource, sid string) error {
	params := json.RawMessage(`{"session_id":"` + sid + `","turns":2}`)
	var out json.RawMessage
	var err error
	if source == web || source == phone {
		out, err = r.d.Call(ctx, devicewire.NodeCall{MachineID: n.m.cfg.ID, Method: "session.items", Params: params, ReadSource: source})
	} else {
		out, err = r.d.CallNode(devicewire.WithReadSource(ctx, source), n.m.cfg.ID, "session.items", params)
	}
	if err == nil && !strings.Contains(string(out), `"to_seq":7`) {
		return errors.New("not the page: " + string(out))
	}
	return err
}

// itemsRead is a read that reached the box and waits for its reply.
type itemsRead struct {
	cancel context.CancelFunc
	reply  chan struct{}
	done   chan error
}

// send starts a read of the box that waits up to given, and returns once the box has it.
func (r *itemsRig) send(source devicewire.ReadSource, sid string, given time.Duration) *itemsRead {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), given)
	r.t.Cleanup(cancel)
	read := &itemsRead{cancel: cancel, done: make(chan error, 1)}
	go func() { read.done <- r.ask(ctx, r.box, source, sid) }()
	synctest.Wait()
	select {
	case read.reply = <-r.box.came:
	default:
		r.t.Fatalf("the %s read of %s did not reach the computer: %v", source, sid, <-read.done)
	}
	return read
}

func (i *itemsRead) answered() error { close(i.reply); return <-i.done }
func (i *itemsRead) canceled() error { i.cancel(); return <-i.done }

// silent leaves a read unanswered until its time is out.
func (r *itemsRig) silent(source devicewire.ReadSource, sid string, given time.Duration) error {
	r.t.Helper()
	err := <-r.send(source, sid, given).done
	if err == nil {
		r.t.Fatal("a read nobody answered worked")
	}
	return err
}

// stick makes the box leave reads of two conversations unanswered.
func (r *itemsRig) stick() {
	r.t.Helper()
	r.silent(web, "s1", 25*time.Second)
	if wait, _ := heldFor(r.silent(web, "s2", 25*time.Second)); wait != 2*time.Second {
		r.t.Fatalf("the second unanswered conversation: told to wait %s, want 2s", wait)
	}
}

// heldFor is how long err tells the hub's client to wait, when it is the refusal of a pause.
func heldFor(err error) (time.Duration, bool) {
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != proto.CodeNodeReadsPaused {
		return 0, false
	}
	var data struct {
		Delivered    string `json:"delivered"`
		Retryable    bool   `json:"retryable"`
		RetryAfterMS int64  `json:"retry_after_ms"`
		MachineName  string `json:"machine_name"`
	}
	ok := json.Unmarshal(re.Data, &data) == nil && data.Retryable && data.Delivered == "none" && data.MachineName == "Box"
	return time.Duration(data.RetryAfterMS) * time.Millisecond, ok
}

// held checks that the web's and the manager's own reads of the box are refused at once, not sent, for wait.
func (r *itemsRig) held(wait time.Duration) {
	r.t.Helper()
	before, start := r.box.got(), time.Now()
	if got, ok := heldFor(r.ask(context.Background(), r.box, web, "s3")); !ok || got != wait {
		r.t.Fatalf("a web read during the pause: refused %v for %s, want for %s", ok, got, wait)
	}
	if err := r.ask(context.Background(), r.box, hsync, "s3"); !HeldBack(err) || !errors.Is(err, context.DeadlineExceeded) {
		r.t.Fatalf("a read of the manager's own during the pause: %v, want what a read that ran out of time gets", err)
	}
	if got := r.box.got(); got != before || !time.Now().Equal(start) {
		r.t.Fatalf("%d reads reached the computer during the pause, after %s", got-before, time.Since(start))
	}
}

// works checks that reads of n go through both ways.
func (r *itemsRig) works(n *itemsNode) {
	r.t.Helper()
	for _, source := range []devicewire.ReadSource{web, hsync} {
		if err := r.ask(context.Background(), n, source, "s3"); err != nil {
			r.t.Fatalf("a %s read of %s: %v", source, n.m.cfg.ID, err)
		}
	}
}

// Two conversations in a row that went out and got no reply pause the computer's reads: none reach it until the pause
// runs out, one trial goes then however many ask, each trial left unanswered makes the next pause longer, up to 8 s,
// and one answered trial opens it at once. The computer next to it is read as ever.
func TestUnansweredItemsReadsPauseTheComputer(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		r.stick()
		for i, pause := range []time.Duration{2, 4, 8, 8} {
			pause *= time.Second
			// The clients come back every second, both ways: none of them reaches the computer.
			for at := time.Duration(0); at < pause; at += time.Second {
				r.held(pause - at)
				r.works(r.by)
				pass(time.Second)
			}
			before := r.box.got()
			trial := r.send(web, "s1", 25*time.Second)
			r.held(itemsTrialRetry)
			if got := r.box.got(); got != before+1 {
				t.Fatalf("pause %d: %d trials went out at its end, want 1", i+1, got-before)
			}
			if i == 3 {
				r.box.set(true, nil)
				if err := trial.answered(); err != nil {
					t.Fatal(err)
				}
				break
			}
			if _, ok := heldFor(<-trial.done); !ok {
				t.Fatal("the trial that got no reply is not told of the next pause")
			}
		}
		r.works(r.box)
		if len(r.log.with("[box]", "session.items answered again")) != 1 || len(r.log.with("[by]", "pause")) != 0 {
			t.Fatalf("the log: %q", r.log.with("session.items"))
		}
	})
}

// One conversation that keeps timing out, whoever asks for it, is its own trouble: every read of the healthy one next
// to it on the same computer reaches it and is answered.
func TestOneSlowConversationPausesNothing(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		healthy := func() {
			t.Helper()
			for _, source := range []devicewire.ReadSource{web, phone, hsync, agent} {
				if err := r.send(source, "healthy", 25*time.Second).answered(); err != nil {
					t.Fatalf("a %s read of the healthy conversation: %v", source, err)
				}
			}
		}
		for _, source := range []devicewire.ReadSource{web, phone, web, hsync, agent} {
			if _, ok := heldFor(r.silent(source, "slow", 25*time.Second)); ok {
				t.Fatalf("the slow conversation alone paused the computer at the %s read", source)
			}
			healthy()
		}
		for range 5 { // nor does it with nothing read in between
			r.silent(web, "slow", 25*time.Second)
		}
		healthy()
		if lines := r.log.with("pause"); len(lines) != 0 {
			t.Fatalf("the log: %q", lines)
		}
	})
}

// It takes two different conversations left unanswered one after the other, and no read answered in between.
func TestItemsPauseTakesTwoConversations(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		for i, sid := range []string{"s1", "s1", "answer", "s2", "answer", "s1", "s1"} {
			if sid == "answer" {
				if err := r.send(hsync, "s3", 25*time.Second).answered(); err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
			} else if _, ok := heldFor(r.silent(web, sid, 25*time.Second)); ok {
				t.Fatalf("step %d: %s began a pause", i, sid)
			}
		}
		if wait, ok := heldFor(r.silent(web, "s2", 25*time.Second)); !ok || wait != 2*time.Second {
			t.Fatalf("the second conversation: refused %v for %s, want a pause of 2s", ok, wait)
		}
		r.held(2 * time.Second)
	})
}

// A phone's reads go to a paused computer and end as they do without a pause. What becomes of them counts: an answer
// ends the pause, and one left unanswered after the pause ran out begins the next, unless a trial is out to tell.
func TestPhoneReadsGoOnDuringAPause(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		unanswered := func(sid string) {
			t.Helper()
			var re *rpc.Error
			if err := r.silent(phone, sid, 25*time.Second); !errors.As(err, &re) || re.Code != devicewire.CodeDeadline {
				t.Fatalf("a phone's unanswered read: %v, want the usual %s", err, devicewire.CodeDeadline)
			}
		}
		unanswered("s1")
		unanswered("s2") // two of them pause the computer like any other
		r.held(2 * time.Second)
		read := r.send(phone, "s1", 25*time.Second)
		if err := r.send(phone, "s2", 25*time.Second).answered(); err != nil {
			t.Fatal(err)
		}
		if err := r.send(web, "s3", 25*time.Second).answered(); err != nil {
			t.Fatalf("a web read after a phone's was answered: %v", err)
		}
		if err := <-read.done; err == nil {
			t.Fatal("a read nobody answered worked")
		}
		r.stick()
		unanswered("s1") // nobody tried since the pause ran out: the next one, of 4 s
		r.held(4 * time.Second)
		read = r.send(phone, "s1", 25*time.Second)
		pass(4 * time.Second)
		trial := r.send(web, "s2", 29*time.Second)
		if err := <-read.done; err == nil {
			t.Fatal("a read nobody answered worked")
		}
		r.held(itemsTrialRetry) // the trial is still the one to tell
		if err := trial.answered(); err != nil {
			t.Fatal(err)
		}
		r.box.set(true, nil)
		r.works(r.box)
	})
}

// slowLink takes a while to write the next line down, once told to.
type slowLink struct {
	io.Writer
	next atomic.Int64
}

func (w *slowLink) Write(p []byte) (int, error) {
	pass(time.Duration(w.next.Swap(0)))
	return w.Writer.Write(p)
}

// The time a read had for its reply begins when it is written whole: a slow link is not a silent computer.
func TestItemsWaitBeginsWhenWritten(t *testing.T) {
	for _, framed := range []bool{false, true} {
		onItemsRig(t, func(t *testing.T, r *itemsRig) {
			toNode, fromHub := io.Pipe()
			toHub, fromNode := io.Pipe()
			link := &slowLink{Writer: fromHub}
			hubSide, nodeSide := rpc.New("h", link), rpc.New("n", fromNode)
			nodeSide.OnRequest = r.box.answer
			if framed {
				hubSide.EnableLanes(nil, nil)
				nodeSide.EnableLanes(nil, nil)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); _ = fromHub.Close(); _ = fromNode.Close() })
			go func() { _ = hubSide.Serve(ctx, toHub) }()
			go func() { _ = nodeSide.Serve(ctx, toNode) }()
			if framed {
				if err := hubSide.UpgradeLanes(ctx); err != nil {
					t.Fatal(err)
				}
			}
			r.box.m.mu.Lock()
			r.box.m.peer = hubSide
			r.box.m.mu.Unlock()
			unanswered := func(sid string, writing time.Duration) bool {
				link.next.Store(int64(writing))
				ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
				defer cancel()
				_, paused := heldFor(r.ask(ctx, r.box, web, sid))
				<-r.box.came
				return paused
			}
			if unanswered("s1", 5500*time.Millisecond) || unanswered("s2", 5500*time.Millisecond) {
				t.Fatalf("framed %v: reads the computer had half a second for paused it", framed)
			}
			if unanswered("s1", 500*time.Millisecond) || !unanswered("s2", 500*time.Millisecond) {
				t.Fatalf("framed %v: two reads it had 5.5 s for did not pause it", framed)
			}
		})
	}
}

// However many readers come back at the moment a pause ends, one of them reaches the computer.
func TestOneTrialAtTheEndOfAPause(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		r.stick()
		pass(2 * time.Second)
		before := r.box.got()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ended := make(chan error, 20)
		for i := range 20 {
			go func() { ended <- r.ask(ctx, r.box, []devicewire.ReadSource{web, agent}[i%2], "s1") }()
		}
		synctest.Wait()
		if got := r.box.got(); got != before+1 || len(ended) != 19 {
			t.Fatalf("%d reads reached the computer and %d were refused, want 1 and 19", got-before, len(ended))
		}
		for range 19 {
			if err := <-ended; err == nil {
				t.Fatal("a read worked while the trial was out")
			}
		}
		close(<-r.box.came)
		if err := <-ended; err != nil {
			t.Fatalf("the trial: %v", err)
		}
	})
}

// When a pause held a web read back, the history sync leaves the trial at its end to the web for 5 s, and takes it
// when nobody came. Without one it goes at once.
func TestSyncLeavesTheTrialToTheWeb(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		sync := func(want time.Duration) {
			t.Helper()
			before := r.box.got()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err := r.ask(ctx, r.box, hsync, "s3")
			if got, _ := heldFor(CodeReadsPaused(err)); got != want || r.box.got() != before {
				t.Fatalf("the sync's read: %v, told to wait %s, want %s; %d reached the computer", err, got, want, r.box.got()-before)
			}
		}
		r.stick() // the web's own read began it: it comes back when it ends
		pass(3 * time.Second)
		sync(4 * time.Second)
		r.silent(web, "s1", 25*time.Second) // so the web has the trial, and the 4 s pause after it
		pass(4 * time.Second)
		sync(5 * time.Second)
		pass(5 * time.Second)
		r.silent(hsync, "s3", 15*time.Second) // nobody came: its turn, and an 8 s pause
		sync(8 * time.Second)
		pass(8 * time.Second)
		trial := r.send(hsync, "s3", 15*time.Second) // that pause held no web read back
		r.held(itemsTrialRetry)
		if err := trial.answered(); err != nil {
			t.Fatal(err)
		}
	})
}

// The other calls of a paused computer go as before.
func TestPausedItemsReadsHoldNothingElseBack(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		r.stick()
		want := []string{"ping", "session.send", "session.start", "session.item", "task.workspace.inspect", "session.watch"}
		for _, method := range want {
			if _, err := r.d.Call(context.Background(), devicewire.NodeCall{MachineID: "box", Method: method,
				Params: json.RawMessage(`{"session_id":"s1","text":"hi"}`)}); err != nil {
				t.Errorf("%s during the pause: %v", method, err)
			}
		}
		r.box.mu.Lock()
		defer r.box.mu.Unlock()
		for _, method := range want {
			if !slices.Contains(r.box.others, method) {
				t.Errorf("%s did not reach the computer: %q", method, r.box.others)
			}
		}
	})
}

// What a read sent before the pause comes back with, either way, changes nothing of it; nor does it count once the
// pause is over.
func TestLateItemsResultsDoNotCount(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		early := r.send(web, "s4", time.Hour)
		late := r.send(web, "s5", 51*time.Second) // a second into the pause
		over := []*itemsRead{r.send(web, "s6", 53*time.Second), r.send(web, "s7", 53*time.Second)}
		r.stick()
		if err := early.answered(); err != nil {
			t.Fatal(err)
		}
		r.held(2 * time.Second) // still paused
		if <-late.done == nil {
			t.Fatal("a read nobody answered worked")
		}
		r.held(time.Second) // and not for longer
		pass(time.Second)
		if err := r.send(web, "s1", 25*time.Second).answered(); err != nil {
			t.Fatal(err)
		}
		for _, read := range over {
			if <-read.done == nil {
				t.Fatal("a read nobody answered worked")
			}
		}
		r.box.set(true, nil)
		r.works(r.box)
	})
}

// A new connection starts afresh, and what the old one's reads come back with is not about it.
func TestItemsPauseIsTheConnections(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		first, second := r.send(web, "s4", 76*time.Second), r.send(hsync, "s5", 76*time.Second)
		r.stick()
		r.held(2 * time.Second)
		r.box.connect(t)
		r.silent(web, "s1", 25*time.Second)
		_, _ = <-first.done, <-second.done
		r.box.set(true, nil)
		r.works(r.box) // one unanswered read on this connection
	})
}

// Reads that say nothing of the computer neither begin a pause nor keep the trial's place, and a trial that ends so
// begins no other pause: canceled, never written, refused by the node, or given too little time to tell.
func TestItemsReadsThatSayNothing(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		nothing := func(sid string) {
			t.Helper()
			if err := r.send(web, sid, 25*time.Second).canceled(); err == nil {
				t.Fatal("a canceled read worked")
			}
			over, cancel := context.WithDeadline(context.Background(), time.Now())
			defer cancel()
			before := r.box.got()
			if err := r.ask(over, r.box, agent, sid); !errors.Is(err, rpc.ErrNotSent) || r.box.got() != before {
				t.Fatalf("a read whose time was up before it went out: %v", err)
			}
			r.box.set(false, &rpc.Error{Code: "forbidden", Message: "no"})
			err := r.ask(context.Background(), r.box, web, sid)
			r.box.set(false, nil)
			var re *rpc.Error
			if !errors.As(err, &re) || re.Code != "forbidden" {
				t.Fatalf("a refused read: %v", err)
			}
			if _, ok := heldFor(r.silent(web, sid, 3*time.Second)); ok {
				t.Fatal("a read given 3 s held the reads back")
			}
		}
		for _, sid := range []string{"s1", "s2", "s3"} {
			nothing(sid)
		}
		r.stick()
		r.held(2 * time.Second)
		pass(2 * time.Second)
		nothing("s1") // each took the trial's place and gave it back
		if wait, _ := heldFor(r.silent(web, "s1", 25*time.Second)); wait != 4*time.Second {
			t.Fatalf("the trial that did tell: %s, want the second pause of 4s", wait)
		}
		r.held(4 * time.Second)
	})
}

// A history backfill of a paused computer is refused before it waits for the one backfill slot.
func TestPausedBackfillDoesNotQueue(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		r.stick()
		release, err := r.d.acquireBackfillRead(context.Background(), r.box.m)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		start, params := time.Now(), json.RawMessage(`{"session_id":"s1","after_seq":0,"limit":500}`)
		ctx, cancel := context.WithTimeout(devicewire.WithReadSource(context.Background(), hsync), 2*time.Second)
		defer cancel()
		_, relayed := r.d.Call(ctx, devicewire.NodeCall{MachineID: "box", Method: "session.items", Params: params, ReadSource: hsync})
		_, own := r.d.CallNode(ctx, "box", "session.items", params)
		if relayed == nil || own == nil || !time.Now().Equal(start) {
			t.Fatalf("backfills during the pause: %v, %v after %s", relayed, own, time.Since(start))
		}
	})
}

// Switched off, every read goes to the computer and waits, with the error it always had.
func TestItemsBackoffSwitchedOff(t *testing.T) {
	t.Setenv(EnvItemsReadBackoff, "off")
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		for i, source := range []devicewire.ReadSource{web, hsync, phone, agent, web, hsync} {
			err := r.silent(source, []string{"s1", "s2", "s3"}[i%3], 25*time.Second)
			var re *rpc.Error
			relayed := source == web || source == phone
			if relayed && (!errors.As(err, &re) || re.Code != devicewire.CodeDeadline) || !relayed && (HeldBack(err) || !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("read %d for %s: %v", i+1, source, err)
			}
		}
		if got := r.box.got(); got != 6 {
			t.Fatalf("%d of 6 reads reached the computer", got)
		}
		if lines := r.log.with("pause"); len(lines) != 0 {
			t.Fatalf("switched off, it still says %q", lines)
		}
	})
}

// The reads are counted by who asked: how many went out, how many are out now and were at once, the longest wait;
// and the log says so by itself.
func TestItemsReadsCountedBySource(t *testing.T) {
	onItemsRig(t, func(t *testing.T, r *itemsRig) {
		first, _ := r.send(web, "s1", 25*time.Second), r.send(web, "s1", 25*time.Second)
		_ = r.send(phone, "s2", 26*time.Second)
		sync, other := r.send(hsync, "s3", time.Hour), r.send(agent, "s3", time.Hour)
		pass(3 * time.Second)
		if err := first.answered(); err != nil {
			t.Fatal(err)
		}
		counted := func(n *itemsNode, source devicewire.ReadSource) itemsReadCount {
			reads, now := &n.m.itemsReads, time.Now()
			reads.mu.Lock()
			defer reads.mu.Unlock()
			return reads.countLocked(reads.sourceLocked(source, now), now)
		}
		for source, want := range map[devicewire.ReadSource]itemsReadCount{
			web:   {sent: 2, out: 1, peak: 2, longest: 3 * time.Second},
			phone: {sent: 1, out: 1, peak: 1, longest: 3 * time.Second},
			hsync: {sent: 1, out: 1, peak: 1, longest: 3 * time.Second},
			agent: {sent: 1, out: 1, peak: 1, longest: 3 * time.Second},
		} {
			if got := counted(r.box, source); got != want {
				t.Errorf("%s: %+v, want %+v", source, got, want)
			}
		}
		if got := counted(r.by, web); got != (itemsReadCount{}) {
			t.Errorf("the other computer: %+v", got)
		}
		pass(23*time.Second + time.Millisecond)
		line := r.log.with("[box] session.items reads in ")
		want := "[box] session.items reads in 26s: web sent=2 out=0 peak=2 unanswered=1 longest=25s; " +
			"phone sent=1 out=0 peak=1 unanswered=1 longest=26s; sync sent=1 out=1 peak=1 longest=26s; other sent=1 out=1 peak=1 longest=26s"
		if len(line) != 1 || line[0] != want {
			t.Fatalf("the line as the pause begins:\n%q\nwant\n%q", line, want)
		}
		// What was still out carries over to the next line, which the refused reads bring about a minute later.
		_, _ = sync.canceled(), other.canceled()
		r.held(2*time.Second - time.Millisecond)
		if lines := r.log.with("result=paused"); len(lines) != 0 {
			t.Fatalf("each refused read left a line: %q", lines)
		}
		r.box.m.itemsPause.mu.Lock()
		r.box.m.itemsPause.until = time.Now().Add(2 * time.Minute)
		r.box.m.itemsPause.mu.Unlock()
		pass(time.Minute)
		r.held(time.Minute)
		line = r.log.with("[box] session.items reads in 1m0s: ")
		want = "[box] session.items reads in 1m0s: web sent=0 out=0 peak=0 refused=2 longest=0s; " +
			"sync sent=0 out=0 peak=1 refused=1 longest=26.001s; other sent=0 out=0 peak=1 longest=26.001s"
		if len(line) != 1 || line[0] != want {
			t.Fatalf("a minute later:\n%q\nwant\n%q", line, want)
		}
		if lines := r.log.with("[by]", "reads in"); len(lines) != 0 {
			t.Fatalf("a quiet computer said %q within a minute", lines)
		}
	})
}
