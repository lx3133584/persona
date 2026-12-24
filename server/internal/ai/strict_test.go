package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

type strictVerdict struct {
	Tier   string   `json:"tier"`
	Reason string   `json:"reason"`
	Urgent bool     `json:"urgent"`
	Tags   []string `json:"tags"`
	More   struct {
		Note string `json:"note"`
	} `json:"more"`
}

func TestStrictObjectTakesOneUnambiguousObjectOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		ok    bool
	}{
		"the object":               {`{"tier":"noise","reason":"a \"list\"","tags":["a","b"],"more":{"note":"n"}}`, true},
		"in a fence":               {"```json\n{\"tier\":\"noise\",\"reason\":\"list\"}\n```", true},
		"in a bare fence":          {" ```\n{\"tier\":\"noise\",\"reason\":\"\"}\n```\n", true},
		"an optional field absent": {`{"tier":"noise","reason":"list"}`, true},
		"nothing":                  {``, false},
		"no object":                {`noise`, false},
		"an array":                 {`[{"tier":"noise","reason":"list"}]`, false},
		"words before":             {`Answer: {"tier":"noise","reason":"list"}`, false},
		"words after":              {`{"tier":"noise","reason":"list"} but keep it`, false},
		"two objects":              {`{"tier":"noise","reason":"list"}{"tier":"fyi","reason":"list"}`, false},
		"a fence and words":        {"```json\n{\"tier\":\"noise\",\"reason\":\"list\"}\n```\nor not", false},
		"another fence":            {"```yaml\n{\"tier\":\"noise\",\"reason\":\"list\"}\n```", false},
		"cut off":                  {`{"tier":"noise","reason":"li`, false},
		"a field missing":          {`{"tier":"noise"}`, false},
		"a field null":             {`{"tier":"noise","reason":null}`, false},
		"a field twice":            {`{"tier":"fyi","reason":"list","tier":"noise"}`, false},
		"twice but for case":       {`{"tier":"fyi","reason":"list","TIER":"noise"}`, false},
		"twice inside":             {`{"tier":"fyi","reason":"list","more":{"note":"a","note":"b"}}`, false},
		"unknown":                  {`{"tier":"noise","reason":"list","keep":true}`, false},
		"unknown inside":           {`{"tier":"noise","reason":"list","more":{"keep":true}}`, false},
		"another type":             {`{"tier":"noise","reason":"list","urgent":"yes"}`, false},
		"an escape JSON has not":   {`{"tier":"noise","reason":"a\d"}`, false},
	} {
		var out strictVerdict
		if err := StrictObject(tc.reply, &out, "tier", "reason"); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		} else if err != nil && !errors.Is(err, ErrAmbiguous) {
			t.Errorf("%s: %v is no ErrAmbiguous", name, err)
		} else if tc.ok && out.Tier != "noise" {
			t.Errorf("%s: read %+v", name, out)
		}
	}
}

type observedVerdict struct {
	strictVerdict
	reply string
}

func (o *observedVerdict) ObserveReply(text string) { o.reply = text }

// Every other purpose goes on reading its model's reply leniently; an out that asks is shown all of it.
func TestJSONStaysLenientAndShowsTheWholeReply(t *testing.T) {
	const reply = `Sure: {"tier":"noise","keep":true,"reason":"a\d"} as asked`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": reply}}})
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(Config{BaseURL: srv.URL, APIKeyFile: key, Model: "m"})
	var plain strictVerdict
	if err := c.JSON(context.Background(), "system", "user", &plain); err != nil || plain.Tier != "noise" {
		t.Fatalf("a plain out: %+v, %v", plain, err)
	}
	var observed observedVerdict
	if err := c.JSON(context.Background(), "system", "user", &observed); err != nil || observed.Tier != "noise" || observed.reply != reply {
		t.Fatalf("an observing out: %+v, %v", observed, err)
	}
}
