package wire

import "time"

// MessageRecord preserves old notification cursors when updating account credentials.
type MessageRecord struct {
	Last string    `json:"last"`
	Seen time.Time `json:"seen"`
}
