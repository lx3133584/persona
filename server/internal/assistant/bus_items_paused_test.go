package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The hub reads an assistant conversation through the manager's durable copy or its engine segments, not straight from
// the computer. A read held back there still reaches the hub under its own code with the time to wait, and the read
// the computer gets is counted for whoever the hub said asked (devices/items_backoff.go, items_reads.go). A phone's is
// never held back: it ends as it did before there was a pause.
func TestPausedItemsReachTheHubFromAssistantConversations(t *testing.T) {
	for name, params := range map[string]string{
		"durable copy":    `{"session_id":"main-chat","after_seq":6,"lazy_images":true}`,
		"engine segments": `{"session_id":"side-chat","turns":2,"lazy_images":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			asked := make(chan devicewire.ReadSource, 64)
			s, _, d, _ := historyFixtureWithHub(t, testLogf(t), func(inner Hub) Hub {
				return &hubOver{Hub: inner, deviceCall: func(ctx context.Context, call DeviceCall) (json.RawMessage, error) {
					if call.Method != DeviceSessionItems {
						return inner.DeviceCall(ctx, call)
					}
					source := devicewire.ReadSourceOf(ctx)
					asked <- source
					if source == devicewire.ReadSourcePhone {
						return nil, context.DeadlineExceeded
					}
					return nil, devices.ReadsPaused("Box", 4*time.Second, nil)
				}}
			})
			if name == "engine segments" {
				if err := d.AdoptConversation(t.Context(), "server", "side-chat", "one", "claude", "h1"); err != nil {
					t.Fatal(err)
				}
			}
			b := NewBusHub(BusOptions{Hub: "http://127.0.0.1:1", Token: "test-only", Devices: &fakeDevices{}})
			b.helloOnce.Do(func() { close(b.helloed) })
			b.svc = s
			for _, source := range []devicewire.ReadSource{devicewire.ReadSourceWeb, devicewire.ReadSourcePhone} {
				req, _ := json.Marshal(devicewire.NodeCall{MachineID: "server", Method: DeviceSessionItems,
					Params: json.RawMessage(params), TimeoutMS: 20_000, ReadSource: source})
				out, err := b.request(t.Context(), devicewire.MethodReadCall, req)
				var coded *rpc.Error
				if source == devicewire.ReadSourcePhone {
					if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &coded) {
						t.Fatalf("%s: %s, %+v; want its time running out", source, out, err)
					}
				} else if !errors.As(err, &coded) || coded.Code != proto.CodeNodeReadsPaused ||
					string(coded.Data) != `{"delivered":"none","retryable":true,"retry_after_ms":4000,"machine_name":"Box"}` {
					t.Fatalf("%s: %s, %+v; want %s", source, out, err, proto.CodeNodeReadsPaused)
				}
				if len(asked) == 0 {
					t.Errorf("%s: the computer was not asked", source)
				}
				for len(asked) > 0 {
					if got := <-asked; got != source {
						t.Errorf("a read for %s was counted for %s", source, got)
					}
				}
			}
		})
	}
}
