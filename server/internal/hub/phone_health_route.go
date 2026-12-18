package hub

import "strings"

// Ignore retired providers even on phones paired before the upgrade.
func isPhoneHealthTool(name string) bool {
	return strings.HasPrefix(name, "phone_health_") ||
		strings.HasPrefix(name, "phone_workouts_") ||
		strings.HasPrefix(name, "phone_workout_")
}
