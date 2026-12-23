// Package handson is the two settings of the guard on a direction lead's own hands-on work
// (docs/assistant/leader-guard.md): their names, their entries in the settings tool and their values.
//
//persona:layer library
package handson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Key is how much hands-on work of its own one turn of a direction lead takes.
const Key = "assistant.leader_hands_on"

const (
	directionPrefix = "direction."
	directionSuffix = ".hands_on"

	remindAt = 6
	refuseAt = 13
	most     = 1000
)

// DirectionKey names the switch of direction id's part in Key.
func DirectionKey(id string) string { return directionPrefix + id + directionSuffix }

// IsDirectionKey recognizes them.
func IsDirectionKey(key string) bool {
	return strings.HasPrefix(key, directionPrefix) && strings.HasSuffix(key, directionSuffix)
}

// MayChange refuses a change of either setting from any but the main conversation: a lead must not loosen its own guard.
func MayChange(key string, isMain bool) error {
	if !isMain && (key == Key || IsDirectionKey(key)) {
		return errors.New("only the main conversation may change the guard on the direction leads' own hands-on work")
	}
	return nil
}

// Setting is Key's entry.
func Setting(actions []string) assistantwire.Setting {
	return assistantwire.Setting{Key: Key, Title: "Direction leads' own hands-on work",
		About: "from which hands-on tool call (running a command, reading or editing a file) of one turn a direction lead is told to hand " +
			"the rest to workers (remind), and from which it is refused more (refuse); 0 leaves that step out; 6 and 13 by default. " +
			"direction.<id>.hands_on switches one direction off. Applies from each lead's next message",
		Value:   `{"remind":6,"refuse":13}; whole numbers, remind below refuse; a key left out keeps its value`,
		Actions: actions}
}

// DirectionSetting is the entry of direction id, called name.
func DirectionSetting(id, name string, actions []string) assistantwire.Setting {
	return assistantwire.Setting{Key: DirectionKey(id), Title: "Direction hands-on guard: " + name,
		About: "whether this direction's lead is reminded and refused when it does too much hands-on work in one turn: inherit (" +
			Key + ") or off; any assistant conversation may read it, but only the main conversation may propose a change",
		Value:   `"inherit" or "off"`,
		Actions: actions}
}

// Counts is Key as saved, nil being the default; 0 leaves a step out.
func Counts(savedRemind, savedRefuse *int) (remind, refuse int) {
	remind, refuse = remindAt, refuseAt
	if savedRemind != nil {
		remind = *savedRemind
	}
	if savedRefuse != nil {
		refuse = *savedRefuse
	}
	return remind, refuse
}

// Show is Key's value as the settings tool gives it.
func Show(remind, refuse int) string { return fmt.Sprintf(`{"remind":%d,"refuse":%d}`, remind, refuse) }

// Read is the value raw sets, false for one that cannot be; a count left out stays as it was.
func Read(raw json.RawMessage, wasRemind, wasRefuse int) (remind, refuse int, ok bool) {
	value := struct {
		Remind *int `json:"remind"`
		Refuse *int `json:"refuse"`
	}{&wasRemind, &wasRefuse}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&value) != nil || d.More() || value.Remind == nil || value.Refuse == nil {
		return 0, 0, false
	}
	remind, refuse = *value.Remind, *value.Refuse
	return remind, refuse, min(remind, refuse) >= 0 && max(remind, refuse) <= most && (refuse == 0 || remind < refuse)
}

// Switch is a direction's value for off, and Off reads it back.
func Switch(off bool) string {
	if off {
		return "off"
	}
	return "inherit"
}

// Off reads a direction's value.
func Off(raw json.RawMessage) (bool, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value != Switch(true) && value != Switch(false) {
		return false, errors.New(`choose "inherit" or "off"`)
	}
	return value == Switch(true), nil
}
