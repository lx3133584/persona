package assistant

import (
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
)

// inboxScope is where an item is from: a GitHub repository (owner/repo, lower case), or else a chat thread's ids.
type inboxScope struct {
	repo string
	keys []string
}

// inboxScopeOf is the scope of item it. Under b.mu.
func inboxScopeOf(it *InboxItem) inboxScope {
	c := it.Connector
	if c == nil {
		return inboxScope{}
	}
	repo, keys := taskapp.ResolveInboxScope(it.Source, c.Thread, func(fn func(key, value string)) {
		for _, tag := range c.Tags {
			fn(tag.Key, tag.Value)
		}
	})
	return inboxScope{repo: repo, keys: keys}
}

func taskOfRepo(t Todo, repo string) bool {
	paths := make([]string, 0, len(t.Agents)+len(t.Spaces))
	for _, a := range t.Agents {
		if a.DismissedAt == nil {
			paths = append(paths, a.Cwd)
		}
	}
	for _, sp := range t.Spaces {
		paths = append(paths, sp.Space)
	}
	return taskapp.TaskMatchesRepo(taskText(t), paths, repo)
}
