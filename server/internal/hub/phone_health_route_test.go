package hub

import (
	"context"
	"encoding/json"
	"testing"
)

// connectPhoneWithOS connects device's app, sends client_hello with osName ("iOS", "iPadOS", "Android", …), and
// registers its phone tools.
func connectPhoneWithOS(t *testing.T, h *Hub, device, name, platform, osName string, tools ...string) *client {
	t.Helper()
	c := &client{hub: h, device: "dev_" + device, role: roleFull, out: make(chan []byte, 16)}
	addTestClient(h, c)
	if osName != "" {
		helloPlatform := platform
		if platform == "ios" {
			helloPlatform = "ios-app"
		}
		hello, _ := json.Marshal(map[string]any{
			"type":     "client_hello",
			"platform": helloPlatform,
			"version":  "1.4.0+52",
			"os":       map[string]any{"name": osName, "version": "26.0"},
		})
		h.onClientHello(c, hello)
		// Drain the hello ack so answerPhoneCall only sees tool_call frames.
		select {
		case <-c.out:
		default:
		}
	}
	reg, _ := json.Marshal(map[string]any{
		"type":        "register_phone",
		"device_id":   device,
		"device_name": name,
		"platform":    platform,
		"tools":       phoneToolsNamed(tools...),
	})
	h.onClientMessage(context.Background(), c, reg)
	waitHelloWrites(t, h)
	return c
}

func TestNonHealthToolsStillRouteToOnlyConnectedIPad(t *testing.T) {
	for _, tool := range []string{"phone_device_info", "phone_calendar_events", "phone_location_current"} {
		t.Run(tool, func(t *testing.T) {
			h, _, _ := primaryPhoneHub(t, tool)
			h.mu.Lock()
			delete(h.phoneTools, "iphone")
			h.mu.Unlock()
			ipad := connectPhoneWithOS(t, h, "ipad", "Test iPad", "ios", "iPadOS", tool)

			done := callPhoneAsync(h, tool, `{}`)
			answerPhoneCall(t, h, ipad, tool, `{"device":"iPad"}`)
			if got := <-done; got.IsError || textOf(got) != `{"device":"iPad"}` {
				t.Fatalf("result = %+v, want iPad answer for non-health tool %s", got, tool)
			}
		})
	}
}

func TestPhoneToolListFiltersIPadHealthTools(t *testing.T) {
	h, _, _ := primaryPhoneHub(t, "phone_device_info")
	h.mu.Lock()
	delete(h.phoneTools, "iphone")
	h.mu.Unlock()
	connectPhoneWithOS(t, h, "ipad", "Test iPad", "ios", "iPadOS",
		"phone_device_info", "phone_health_summary", "phone_workouts_recent", "phone_workout_detail")

	listed := map[string]bool{}
	for _, tool := range h.phoneToolList() {
		listed[tool.Name] = true
	}
	if !listed["phone_device_info"] {
		t.Fatalf("expected phone_device_info from iPad to remain listed: %v", listed)
	}
	for _, forbidden := range []string{"phone_health_summary", "phone_workouts_recent", "phone_workout_detail"} {
		if listed[forbidden] {
			t.Fatalf("iPadOS health tool %s must not be advertised in phoneToolList: %v", forbidden, listed)
		}
	}
}

func TestOldPhoneCannotOfferOrInvokeRetiredTools(t *testing.T) {
	h, _, _ := primaryPhoneHub(t, "phone_device_info", "phone_health_summary", "phone_workout_detail", "phone_health_write_sample")
	for _, name := range []string{"phone_health_summary", "phone_workout_detail", "phone_health_write_sample"} {
		if result := h.callPhone(t.Context(), name, nil); !result.IsError || h.queuedWriteClient(name) != nil {
			t.Fatalf("retired tool available: %s", name)
		}
	}
}
