package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// ErrAmbiguous: a reply is not exactly one JSON object that can be read only one way.
var ErrAmbiguous = errors.New("ai: the reply is not one unambiguous JSON object")

// StrictObject decodes a reply that must be the model's exact word into out: one JSON object (a code fence around all of
// it aside), nothing before or after it, nothing repaired, every field one out knows and of its type, none given twice,
// and those of required present and not null. On an error out may hold part of the reply: use none of it.
func StrictObject(reply string, out any, required ...string) error {
	data := []byte(unfenced(reply))
	keys, err := objectKeys(data)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAmbiguous, err)
	}
	for _, name := range required {
		if !slices.Contains(keys, name) {
			return fmt.Errorf("%w: no %q", ErrAmbiguous, name)
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("%w: %w", ErrAmbiguous, err)
	}
	return nil
}

// unfenced is a reply without the one Markdown code fence that holds all of it.
func unfenced(reply string) string {
	text := strings.TrimSpace(reply)
	body, ok := strings.CutPrefix(text, "```")
	if !ok {
		return text
	}
	first, rest, ok := strings.Cut(body, "\n")
	inner, closed := strings.CutSuffix(rest, "```")
	if lang := strings.TrimSpace(first); !ok || !closed || lang != "" && !strings.EqualFold(lang, "json") {
		return text
	}
	return strings.TrimSpace(inner)
}

// objectKeys is the top-level names with a value of the one object data is. An error: it is not one object, or names a
// field twice at any depth (names that differ only in case are one: encoding/json reads them so).
func objectKeys(data []byte) ([]string, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil {
		return nil, err
	} else if t != json.Delim('{') {
		return nil, ErrNoObject
	}
	keys, err := objectFields(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is more after the object")
	}
	return keys, nil
}

// objectFields reads the rest of an object whose { was read, through its }.
func objectFields(d *json.Decoder) (keys []string, err error) {
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		if fold := strings.ToLower(name); seen[fold] {
			return nil, fmt.Errorf("%q is there twice", name)
		} else {
			seen[fold] = true
		}
		null, err := skipValue(d)
		if err != nil {
			return nil, err
		}
		if !null {
			keys = append(keys, name)
		}
	}
	_, err = d.Token()
	return keys, err
}

func skipValue(d *json.Decoder) (null bool, err error) {
	t, err := d.Token()
	switch {
	case err != nil:
		return false, err
	case t == json.Delim('{'):
		_, err = objectFields(d)
	case t == json.Delim('['):
		for d.More() && err == nil {
			_, err = skipValue(d)
		}
		if err == nil {
			_, err = d.Token()
		}
	}
	return t == nil, err
}
