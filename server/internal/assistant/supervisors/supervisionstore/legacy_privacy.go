package supervisionstore

import (
	"encoding/json"
	"strings"

	"github.com/nwverse/persona/sdk/go/wire"
)

// RedactLegacyGroups removes private work from every legacy display home before
// the conversation groups can be folded into the secretary projection. Raw fields
// preserve the existing group/task contract, including fields outside the SDK view.
func RedactLegacyGroups[G any](groups []G, hiddenTasks map[string]bool, hiddenSession func(string) bool, userCheck func(string) bool) ([]G, error) {
	if len(groups) == 0 {
		return groups, nil
	}
	raw, err := json.Marshal(groups)
	if err != nil {
		return nil, err
	}
	var rows []map[string]json.RawMessage
	if err = json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	redactTaskList := func(rawTasks json.RawMessage, counts *wire.SupervisorProjectionCounts, running *bool, checkRunning bool) ([]json.RawMessage, error) {
		var tasks []json.RawMessage
		if err := json.Unmarshal(rawTasks, &tasks); err != nil {
			return nil, err
		}
		visible := make([]json.RawMessage, 0, len(tasks))
		for _, task := range tasks {
			var view struct {
				ID     string                           `json:"id"`
				State  string                           `json:"state"`
				Agents []wire.SupervisorProjectionAgent `json:"agents"`
				Lead   *wire.SupervisorProjectionAgent  `json:"lead,omitempty"`
			}
			if err := json.Unmarshal(task, &view); err != nil {
				return nil, err
			}
			if hiddenTasks[view.ID] {
				continue
			}
			agents, changed := visibleAgents(view.Agents, hiddenSession)
			leadHidden := view.Lead != nil && hiddenSession(string(view.Lead.SessionID))
			if changed || leadHidden {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(task, &fields); err != nil {
					return nil, err
				}
				fields["agents"], err = json.Marshal(agents)
				if err != nil {
					return nil, err
				}
				if lead := singleVisibleLead(agents); lead != nil {
					fields["lead"], err = json.Marshal(lead)
					if err != nil {
						return nil, err
					}
				} else {
					delete(fields, "lead")
				}
				task, err = json.Marshal(fields)
				if err != nil {
					return nil, err
				}
			}
			AddTreeCount(counts, view.State)
			if view.State == "review" && userCheck(view.ID) {
				counts.UserCheck++
			}
			if checkRunning {
				*running = *running || agentsRunning(agents)
			}
			visible = append(visible, task)
		}
		return visible, nil
	}
	kept := make([]map[string]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		var id string
		if err = json.Unmarshal(row["id"], &id); err != nil {
			return nil, err
		}
		if hiddenSession(id) {
			continue
		}
		counts, running := wire.SupervisorProjectionCounts{}, false
		visible, err := redactTaskList(row["tasks"], &counts, &running, true)
		if err != nil {
			return nil, err
		}
		row["tasks"], err = json.Marshal(visible)
		if err != nil {
			return nil, err
		}
		if rawFolded, ok := row["folded_tasks"]; ok {
			folded, err := redactTaskList(rawFolded, &counts, &running, false)
			if err != nil {
				return nil, err
			}
			if len(folded) == 0 {
				delete(row, "folded_tasks")
				delete(row, "folded_count")
			} else {
				row["folded_tasks"], err = json.Marshal(folded)
				if err != nil {
					return nil, err
				}
				row["folded_count"], err = json.Marshal(len(folded))
				if err != nil {
					return nil, err
				}
			}
		} else {
			delete(row, "folded_count")
		}
		row["counts"], err = json.Marshal(counts)
		if err != nil {
			return nil, err
		}
		if rawSessions, ok := row["sessions"]; ok {
			var sessions []json.RawMessage
			if err = json.Unmarshal(rawSessions, &sessions); err != nil {
				return nil, err
			}
			shown := make([]json.RawMessage, 0, len(sessions))
			for _, session := range sessions {
				var view struct {
					ID    string `json:"session_id"`
					State string `json:"state"`
				}
				if err = json.Unmarshal(session, &view); err != nil {
					return nil, err
				}
				if !hiddenSession(view.ID) {
					shown = append(shown, session)
					// A visible direct session at work keeps its home running, as the tree's setSessions marks it.
					running = running || view.State == "working"
				}
			}
			if len(shown) == 0 {
				delete(row, "sessions")
			} else {
				row["sessions"], err = json.Marshal(shown)
				if err != nil {
					return nil, err
				}
			}
		}
		row["running"], err = json.Marshal(running)
		if err != nil {
			return nil, err
		}
		kept = append(kept, row)
	}
	raw, err = json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	var out []G
	err = json.Unmarshal(raw, &out)
	return out, err
}

func singleVisibleLead(agents []wire.SupervisorProjectionAgent) *wire.SupervisorProjectionAgent {
	if len(agents) != 1 || hasIndependentVisibleChild(agents[0].Children) {
		return nil
	}
	lead := agents[0]
	lead.Children = nil
	return &lead
}

func hasIndependentVisibleChild(children []wire.SupervisorProjectionAgent) bool {
	for _, c := range children {
		if !strings.Contains(string(c.SessionID), "@") || hasIndependentVisibleChild(c.Children) {
			return true
		}
	}
	return false
}

func visibleAgents(agents []wire.SupervisorProjectionAgent, hidden func(string) bool) ([]wire.SupervisorProjectionAgent, bool) {
	out := make([]wire.SupervisorProjectionAgent, 0, len(agents))
	changed := false
	for _, agent := range agents {
		if hidden(string(agent.SessionID)) {
			changed = true
			continue
		}
		children, nested := visibleAgents(agent.Children, hidden)
		if nested {
			agent.Children = children
			changed = true
		}
		out = append(out, agent)
	}
	return out, changed
}

func agentsRunning(agents []wire.SupervisorProjectionAgent) bool {
	for _, agent := range agents {
		if agent.State == "working" || agentsRunning(agent.Children) {
			return true
		}
	}
	return false
}
