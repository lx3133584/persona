package codexheld

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/node/usagezst"
	"github.com/nwverse/persona/server/internal/proto"
)

// Written says where a conversation has the message with that id, of where Codex keeps what it was sent: passed for its
// own queue (the ids in it), handed for the conversation's rollout and the history database the App moves its chats to,
// which can have one chat under several thread ids ("" when there is no such file). A turn that was asked for with an id
// (its clientUserMessageId) has it on the user message: client_id in the rollout, clientId in the database. Words that
// only mention the id do not count. An error with "" says that it could not look everywhere.
func Written(ctx context.Context, id string, queued []string, rollout, db string, threads []string,
	query func(ctx context.Context, db, sql string, into any) error) (at proto.EchoQueue, err error) {
	if slices.Contains(queued, id) {
		return proto.EchoQueuePassed, nil
	}
	if rollout != "" {
		var has bool
		if has, err = inRollout(rollout, id); has {
			return proto.EchoQueueHanded, nil
		}
	}
	if db == "" {
		return "", err
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	in := make([]string, len(threads))
	for i, thread := range threads {
		in[i] = quote(thread)
	}
	var rows []struct{}
	dbErr := query(ctx, db, "SELECT 1 AS found FROM thread_items WHERE thread_id IN ("+strings.Join(in, ", ")+
		") AND json_extract(item_json, '$.clientId') = "+quote(id)+" LIMIT 1", &rows)
	if len(rows) > 0 {
		return proto.EchoQueueHanded, nil
	}
	return "", errors.Join(err, dbErr)
}

func inRollout(path, id string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	reader, done, err := usagezst.OpenFile(f)
	if err != nil {
		return false, err
	}
	defer done()
	quoted, err := json.Marshal(id)
	if err != nil {
		return false, err
	}
	r := bufio.NewReaderSize(reader, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, quoted) && carries(line, id) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func carries(line []byte, id string) bool {
	var l struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
			Item struct {
				Type     string `json:"type"`
				ClientID string `json:"client_id"`
			} `json:"item"`
		} `json:"payload"`
	}
	return json.Unmarshal(line, &l) == nil && l.Type == "event_msg" && l.Payload.Type == "item_completed" &&
		l.Payload.Item.Type == "UserMessage" && l.Payload.Item.ClientID == id
}
