package proto

import (
	"encoding/json"
	"testing"
	"unsafe"
)

func TestSessionListBucketWireAndSize(t *testing.T) {
	if got := unsafe.Sizeof(Session{}); got != 1528 {
		t.Fatalf("Session size = %d, want 1528", got)
	}
	var ordinary Session
	ordinary.SessionID = "s-ordinary"
	ordinary.SetListBucket(ListBucketUnset)
	if ordinary.Hierarchy != nil {
		t.Fatal("unset list bucket must not allocate SessionHierarchy")
	}
	raw, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["list_bucket"]; ok {
		t.Fatalf("ordinary session must omit list_bucket: %s", raw)
	}

	for _, tc := range []struct {
		bucket ListBucket
		wire   string
		auto   bool
	}{
		{ListBucketStandard, `"standard"`, false},
		{ListBucketScheduled, `"scheduled"`, true},
		{ListBucketInbox, `"inbox"`, true},
	} {
		var s Session
		s.SessionID = "s-" + tc.bucket.String()
		s.SetListBucket(tc.bucket)
		if s.ListBucket() != tc.bucket || s.ListBucket().IsAutomated() != tc.auto || !s.ListBucket().Valid() {
			t.Fatalf("bucket %v state mismatch", tc.bucket)
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		fields = nil
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		if got := string(fields["list_bucket"]); got != tc.wire {
			t.Fatalf("bucket %v wire = %s, want %s", tc.bucket, got, tc.wire)
		}
		var decoded Session
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.ListBucket() != tc.bucket {
			t.Fatalf("round-trip bucket = %v, want %v", decoded.ListBucket(), tc.bucket)
		}
		// Clearing back to unset releases empty hierarchy.
		cp := decoded
		cp.SetListBucket(ListBucketUnset)
		if cp.Hierarchy != nil || decoded.ListBucket() != tc.bucket {
			t.Fatalf("copy-on-write clear failed: cp.Hierarchy=%v decoded=%v", cp.Hierarchy, decoded.ListBucket())
		}
	}

	// Unknown or older-hub values decode safely as unset (non-automated).
	for _, payload := range []string{
		`{"session_id":"old"}`,
		`{"session_id":"unknown","list_bucket":"future_kind"}`,
		`{"session_id":"empty","list_bucket":""}`,
	} {
		var decoded Session
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if decoded.ListBucket() != ListBucketUnset || decoded.ListBucket().IsAutomated() {
			t.Fatalf("%s: got %v", payload, decoded.ListBucket())
		}
	}
}
