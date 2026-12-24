package codexqueue

import "context"

// Pending reports whether Codex's own queue still has the message sent to the thread as id. call is an app-server's.
func Pending(ctx context.Context, call func(ctx context.Context, method string, params, into any) error, thread, id string) (bool, error) {
	params := map[string]any{"threadId": thread}
	for {
		var page struct {
			Data []struct {
				ClientID string `json:"clientUserMessageId"`
			} `json:"data"`
			Next string `json:"nextCursor"`
		}
		if err := call(ctx, "thread/queue/list", params, &page); err != nil {
			return false, err
		}
		for _, message := range page.Data {
			if message.ClientID == id {
				return true, nil
			}
		}
		if page.Next == "" {
			return false, nil
		}
		params["cursor"] = page.Next
	}
}
