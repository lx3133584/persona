package apierr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A conversation read held back because its computer leaves them unanswered is a 503 the client may retry, with the
// wait in seconds, rounded up, in the header and in milliseconds in the body.
func TestReadsPausedIsRetryable(t *testing.T) {
	for data, wait := range map[string]string{
		`{"delivered":"none","retryable":true,"retry_after_ms":2000}`:                       "2",
		`{"delivered":"none","retryable":true,"retry_after_ms":2001}`:                       "3",
		`{"delivered":"none","retryable":true,"retry_after_ms":1,"machine_name":"Kitchen"}`: "1",
		`{"delivered":"none","retryable":true}`:                                             "",
	} {
		rec := httptest.NewRecorder()
		body := call(t, langWriter{rec, i18n.ZhHans}, rec, &rpc.Error{Code: proto.CodeNodeReadsPaused, Message: "not answering", Data: json.RawMessage(data)})
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != wait || body["retryable"] != true ||
			body["code"] != proto.CodeNodeReadsPaused || body["error"] != i18n.T(i18n.ZhHans, "rpc-errors.reads_paused") {
			t.Errorf("%s: %d, Retry-After %q, %v", data, rec.Code, rec.Header().Get("Retry-After"), body)
		}
		want := i18n.T(i18n.ZhHans, "apierr-apierr.computer_reads_paused_here")
		if body["machine_name"] == "Kitchen" {
			want = i18n.T(i18n.ZhHans, "apierr-apierr.computer_reads_paused", i18n.Args{"machine": "Kitchen"})
		}
		if body["user_message"] != want {
			t.Errorf("%s: it says %q, want %q", data, body["user_message"], want)
		}
	}
	// Another refusal that carries a wait keeps its own answer.
	rec := httptest.NewRecorder()
	call(t, langWriter{rec, i18n.ZhHans}, rec, &rpc.Error{Code: "conversation_busy", Message: "busy", Data: json.RawMessage(`{"retry_after_ms":2000}`)})
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("conversation_busy got Retry-After %q", got)
	}
}
