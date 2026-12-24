// Package codexheld keeps the messages that wait for a busy Codex App conversation in the node's data directory, so a
// node that starts again still has them, in the order they were sent.
//
// One file per conversation, readable by its user alone, holds what waits: the words, the pictures' paths and the ids.
// The send is answered `queued` only once the file has the message. The file also says when a turn was asked for with a
// message, before the request goes out: a node that finds that and no outcome does not know whether the App got it. It
// looks for the message's id in what Codex wrote and never asks again by itself (Step). Once a message went in, or was
// given up, its words, paths and language are gone from the file; the id and the outcome stay for keepEnded, so that the
// same send coming again is answered and not repeated.
//
//persona:layer application
package codexheld

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/link"
	"github.com/nwverse/persona/server/internal/node/resident"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// DirName is the messages' directory under the node's data directory.
const DirName = "codex-held"

// keepEnded is how long the id and the outcome of a message stay once it no longer waits.
const keepEnded = 7 * 24 * time.Hour

// Message is one that was sent while its conversation ran a turn.
type Message struct{ on record }

// record is a message on disk.
type record struct {
	ID      wireids.ClientMsgID `json:"id"` // its clientUserMessageId
	Session wireids.SessionID   `json:"session"`
	Text    string              `json:"text,omitempty"`
	Paths   []string            `json:"paths,omitempty"` // the pictures, saved on this computer
	Lang    string              `json:"lang,omitempty"`  // its sender's language
	Echo    json.RawMessage     `json:"echo,omitempty"`  // the node's record of the send (echo.go)
	At      time.Time           `json:"at"`              // when it was sent
	// Asked is when a turn with it was last asked for, and Turn the id that turn carries: the first message's of those
	// that went together.
	Asked time.Time           `json:"asked,omitzero"`
	Turn  wireids.ClientMsgID `json:"turn,omitempty"`
	// Own: Codex's own queue was given it, and it is not known to be out of there. See file.behind.
	Own bool `json:"own,omitempty"`
	// Refused: that queue refused it once, while another was in there. Once more and it is given up.
	Refused bool `json:"refused,omitempty"`

	Queue proto.EchoQueue `json:"queue"` // see Message.Queue
	Ended time.Time       `json:"ended,omitzero"`
	Told  bool            `json:"told,omitempty"` // the hub was told how it ended
}

// New is a message with that text and those pictures, to go in under id.
func New(id, text string, paths ...string) Message {
	return Message{record{ID: wireids.ClientMsgID(id), Text: text, Paths: paths, Queue: proto.EchoQueueHeld}}
}

// SentTo is m as it was sent to session at that time, in its sender's language, with the node's record of the send.
func (m Message) SentTo(session, lang string, at time.Time, echo json.RawMessage) Message {
	m.on.Session, m.on.Lang, m.on.At, m.on.Echo = wireids.SessionID(session), lang, at, echo
	return m
}

func (m Message) ID() string            { return m.on.ID.String() }
func (m Message) Session() string       { return m.on.Session.String() }
func (m Message) Lang() string          { return m.on.Lang }
func (m Message) SentAt() time.Time     { return m.on.At }
func (m Message) Echo() json.RawMessage { return m.on.Echo }

// Queue is where m stands: held while it waits, handed once Codex has it, passed when that is in Codex's own queue, lost
// when it may have gone in (nobody sends it again), dropped when it did not and no longer waits.
func (m Message) Queue() proto.EchoQueue { return m.on.Queue }

func (r record) waits() bool { return r.Queue == proto.EchoQueueHeld }

// end says how r ended and lets go of what it said.
func (r *record) end(queue proto.EchoQueue, now time.Time) {
	r.Queue, r.Ended, r.Told = queue, now, false
	r.Own = queue == proto.EchoQueuePassed || r.Own && queue == proto.EchoQueueLost
	r.Text, r.Paths, r.Lang, r.Echo = "", nil, "", nil
}

// forgotten: r ended so long ago that not even its id has to stay.
func (r record) forgotten() bool { return !r.waits() && time.Since(r.Ended) > keepEnded }

// Thread is a conversation of the Codex App and the messages sent to it.
type Thread struct{ on file }

// file is a conversation on disk.
type file struct {
	Home     string   `json:"home"`
	Thread   string   `json:"thread"`
	Path     string   `json:"path,omitempty"` // its rollout, "" when it has none
	Messages []record `json:"messages"`       // in the order sent
}

// Where is the Codex home the conversation is in, its thread there and its rollout, "" when it has none.
func (t Thread) Where() (home, thread, rollout string) { return t.on.Home, t.on.Thread, t.on.Path }

// Waiting are the messages that wait, in the order sent.
func (t Thread) Waiting() (msgs []Message) {
	for _, r := range t.on.Messages {
		if r.waits() {
			msgs = append(msgs, Message{r})
		}
	}
	return msgs
}

// Waits reports whether a message of the conversation does.
func (t Thread) Waits() bool { return slices.ContainsFunc(t.on.Messages, record.waits) }

// Find is the message sent as id.
func (t Thread) Find(id string) (Message, bool) {
	i := slices.IndexFunc(t.on.Messages, func(r record) bool { return r.ID.String() == id })
	if i < 0 {
		return Message{}, false
	}
	return Message{t.on.Messages[i]}, true
}

// put adds r after what was sent before it, in place of an earlier try under its id.
func (t *file) put(r record) {
	t.Messages = append(slices.DeleteFunc(t.Messages, func(o record) bool { return o.ID == r.ID }), r)
}

// Store is where a node keeps them. The zero Store holds nothing and takes nothing.
type Store struct{ dir string }

// In is the store of the node whose data directory is dataDir, "" when it has none.
func In(dataDir string) Store {
	if dataDir == "" {
		return Store{}
	}
	return Store{dir: filepath.Join(dataDir, DirName)}
}

func (s Store) path(home, thread string) string {
	sum := sha256.Sum256([]byte(home + "\x00" + thread))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// Read is the conversation as it is on disk now.
func (s Store) Read(home, thread string) (Thread, error) {
	t, err := s.read(home, thread)
	return Thread{t}, err
}

func (s Store) read(home, thread string) (file, error) {
	t := file{Home: home, Thread: thread}
	if s.dir == "" {
		return t, nil
	}
	got, err := readFile(s.path(home, thread))
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	return got, nil
}

// readFile reads one file. Files are replaced whole, so one that does not parse was spoiled by something else: it is
// removed, and what the hub kept of its messages says that they were lost (echo.go).
func readFile(path string) (t file, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return file{}, err
	}
	if err = json.Unmarshal(raw, &t); err == nil && (t.Home == "" || t.Thread == "") {
		err = errors.New("it names no conversation")
	}
	if err != nil {
		return file{}, errors.Join(fmt.Errorf("the waiting messages in %s cannot be read: %w", filepath.Base(path), err), os.Remove(path))
	}
	return t, nil
}

// All are the conversations on disk, and what is wrong with the files that do not read as one.
func (s Store) All() (threads []Thread, bad error) {
	if s.dir == "" {
		return nil, nil
	}
	names, err := filepath.Glob(filepath.Join(s.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		t, err := readFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			bad = errors.Join(bad, err)
			continue
		}
		threads = append(threads, Thread{t})
	}
	return threads, bad
}

// Sent is the message a session was sent as id at that time.
func (s Store) Sent(session, id string, at time.Time) (Message, bool) {
	threads, _ := s.All()
	for _, t := range threads {
		if m, ok := t.Find(id); ok && m.Session() == session && m.SentAt().Equal(at) {
			return m, true
		}
	}
	return Message{}, false
}

// lock keeps other node processes of this data directory from the conversation: one that is on its way out can still
// run beside the one that replaces it. Conversations share a fixed set of lock files, which stay.
func (s Store) lock(home, thread string) (release func(), err error) {
	return link.LockFile(filepath.Join(s.dir, "."+filepath.Base(s.path(home, thread))[:3]+".lock"), false)
}

// Put keeps m, sent last, until the conversation's turn ends. path is its rollout now. It waits while another process
// has the conversation, as long as ctx lasts; once it returns nil the message outlives the node.
func (s Store) Put(ctx context.Context, home, thread, path string, m Message) error {
	return s.update(ctx, home, thread, func(t *file) { t.Path = path; t.put(m.on) })
}

func (s Store) update(ctx context.Context, home, thread string, change func(*file)) error {
	if s.dir == "" {
		return errors.New("the node has no data directory")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	for {
		release, err := s.lock(home, thread)
		if err == nil {
			defer release()
			break
		}
		if !errors.Is(err, link.ErrLocked) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	t, err := s.read(home, thread)
	if err != nil {
		return err
	}
	change(&t)
	return s.write(t)
}

// write replaces the conversation's file, or removes it once nothing is left to say of it.
func (s Store) write(t file) error {
	t.Messages = slices.DeleteFunc(t.Messages, record.forgotten)
	path := s.path(t.Home, t.Thread)
	if len(t.Messages) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := resident.WritePrivateFile(path, raw); err != nil {
		return err
	}
	// The rename is durable once the directory is. Windows cannot sync one.
	if dir, err := os.Open(s.dir); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}
