package hub

import "testing"

func TestRetiredPhoneToolFamilies(t *testing.T) {
	for _, name := range []string{"phone_health_summary", "phone_health_write_sample", "phone_workouts_recent", "phone_workout_detail"} {
		if !isPhoneHealthTool(name) {
			t.Errorf("%s would still be offered", name)
		}
	}
	for _, name := range []string{"phone_calendar_events", "phone_calendar_create_event", "phone_contacts_search", "phone_location_current", "phone_device_info", "phone_reminders_create"} {
		if isPhoneHealthTool(name) {
			t.Errorf("%s should still be available", name)
		}
	}
}
