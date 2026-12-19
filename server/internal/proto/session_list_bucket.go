package proto

import "encoding/json"

// ListBucket classifies an assistant conversation into a primary or hidden automated list bucket.
// Its JSON is a string ("standard", "scheduled", "inbox"); ListBucketUnset (zero) is omitted on the
// wire so ordinary rows carry no extra key and keep SessionHierarchy nil. Standard-promoted automated
// rows (main, leader, pinned) use ListBucketStandard so clients do not re-classify them from origin.
// Unknown values decode as ListBucketUnset (treated as standard).
type ListBucket uint8

const (
	ListBucketUnset ListBucket = iota
	ListBucketStandard
	ListBucketScheduled
	ListBucketInbox
)

// Valid reports whether b is a known ListBucket value.
func (b ListBucket) Valid() bool {
	return b == ListBucketUnset || b == ListBucketStandard || b == ListBucketScheduled || b == ListBucketInbox
}

// IsAutomated reports whether b belongs in a hidden automated bucket (scheduled or inbox).
func (b ListBucket) IsAutomated() bool {
	return b == ListBucketScheduled || b == ListBucketInbox
}

// ClearAutomated promotes an automated bucket to ListBucketStandard and leaves non-automated values intact.
func (b ListBucket) ClearAutomated() ListBucket {
	if b.IsAutomated() {
		return ListBucketStandard
	}
	return b
}

func (b ListBucket) String() string {
	switch b {
	case ListBucketStandard:
		return "standard"
	case ListBucketScheduled:
		return "scheduled"
	case ListBucketInbox:
		return "inbox"
	default:
		return ""
	}
}

// ParseListBucket parses a wire list_bucket string. Empty and unknown values decode as ListBucketUnset.
func ParseListBucket(s string) ListBucket {
	switch s {
	case "standard":
		return ListBucketStandard
	case "scheduled":
		return ListBucketScheduled
	case "inbox":
		return ListBucketInbox
	default:
		return ListBucketUnset
	}
}

func (b ListBucket) MarshalJSON() ([]byte, error) { return json.Marshal(b.String()) }

func (b *ListBucket) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return err
	}
	*b = ParseListBucket(name)
	return nil
}
