package testkit

import (
	"encoding/json"
	"sync"
)

// HerdrFront lets a scripted herdr say what is in front of its panes as a real one does: the Agent it last listed there.
type HerdrFront struct {
	mu     sync.Mutex
	agents map[string]string
}

// Reply is result, the scripted answer to method, unless that asks what is in front of pane and the test did not script
// it. The process it then names does not exist. A test that scripts a fixed list tells it right away: a real herdr knows
// its Agents before it is asked to list them.
func (f *HerdrFront) Reply(method, pane string, scripted bool, result any) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case "session.snapshot", "agent.list":
		type list struct {
			Agents []struct {
				Agent string `json:"agent"`
				Pane  string `json:"pane_id"`
			} `json:"agents"`
		}
		var said struct {
			list
			Snapshot list `json:"snapshot"`
		}
		if b, err := json.Marshal(result); err != nil || json.Unmarshal(b, &said) != nil {
			return result
		}
		f.agents = map[string]string{}
		for _, a := range append(said.Agents, said.Snapshot.Agents...) {
			f.agents[a.Pane] = a.Agent
		}
	case "pane.process_info":
		if agent := f.agents[pane]; agent != "" && !scripted {
			return map[string]any{"process_info": map[string]any{
				"foreground_processes": []any{map[string]any{"pid": 1 << 30, "name": agent, "argv": []string{agent}}}}}
		}
	}
	return result
}
