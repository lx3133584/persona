package httpauth

import (
	"time"

	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
)

// CredentialStatus is what a manager hears of a device credential, by the tokens the hub keeps; signedOut says the hub
// signed it out already. A credential the hub does not know counts as signed out and as nobody's device.
func CredentialStatus(tokens []db.DeviceToken, id string, signedOut bool) bus.CredentialStatus {
	for _, token := range tokens {
		if token.ID == id {
			expired := token.ExpiresAt != nil && !time.Now().Before(*token.ExpiresAt)
			return bus.CredentialStatus{Revoked: signedOut || token.RevokedAt != nil || expired, OwnerDevice: token.Role == "full" && token.Kind != "link"}
		}
	}
	return bus.CredentialStatus{Revoked: true}
}
