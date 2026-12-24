package extmgr

import (
	"net/http"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// The Inbox's AI twin is retired. Its settings (inbox.agent.* and inbox.agent_rules in the settings store, inbox.agent in
// manager.json) stay as the owner left them and have no effect: an app from before still reads the switch, as off and not
// changeable, and a change is refused.

// inboxTwinSetting is the switch as those apps read it; the options they do not find they hide.
type inboxTwinSetting struct {
	Enabled  bool `json:"enabled"`
	Writable bool `json:"writable"`
	Retired  bool `json:"retired"`
}

func (h *Manager) inboxTwinSettingsRoutes(api *http.ServeMux) {
	api.HandleFunc("GET /api/v1/settings/inbox-twin", h.inboxTwinSettingsHTTP)
	api.HandleFunc("PUT /api/v1/settings/inbox-twin", h.inboxTwinSettingsHTTP)
}

func (h *Manager) inboxTwinSettingsHTTP(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r.Context())
	if p.Role != roleFull || p.Paired || p.Extension != "" {
		writeErr(w, http.StatusForbidden, i18n.Err("hub-self_settings.inbox_twin_full_access"))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErrCode(w, http.StatusConflict, assistantwire.CodeInboxTwinRetired, i18n.Err("hub-self_settings.inbox_twin_retired"))
		return
	}
	writeJSON(w, inboxTwinSetting{Retired: true})
}
