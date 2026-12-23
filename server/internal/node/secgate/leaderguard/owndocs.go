package leaderguard

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// ownDocs knows the leads' own rules, direction notes, skills and memory: reading them is not hands-on work. A
// repository's or a workspace's AGENTS.md and MEMORY.md are not among them.
type ownDocs struct {
	home      string // the user's home folder
	assistant string // the folder the leads work in
}

// ownDocNames are the paths these documents go by.
var ownDocNames = lazyre.New(`/\.persona/assistant/(?:directions(?:/|$)|(?:AGENTS|CLAUDE)\.md$)` +
	`|/\.agents/(?:skills|practices)(?:/|$)` +
	`|/\.(?:claude|codex|gemini)/(?:[^/]+/)*skills(?:/|$)` +
	`|/\.(?:claude|codex|gemini|persona/profiles/[^/]+)/(?:skills(?:/|$)|(?:AGENTS|CLAUDE|GEMINI)\.md$)` +
	`|/projects/[^/]+/memory(?:/|$)`)

// owns says p, as a command or a tool names it from cwd, is one of these documents: by its name, or because it really
// lies where one of the names leads. Any of them may be a link, up to the assistant folder and each single skill.
func (d ownDocs) owns(p, cwd string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	p = under(cwd, p)
	if ownDocNames.MatchString(p) && !slices.Contains(strings.Split(p, "/"), "..") {
		return true
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = d.home + p[1:]
	}
	place := realPath(p)
	return place != "" && d.leadsTo(place)
}

func under(cwd, p string) string {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") {
		return p
	}
	return strings.TrimRight(cwd, "/") + "/" + p
}

// realPath is p without links. What does not exist, such as a pattern the shell would expand, keeps its name below the
// folder that does. "" when that cannot be told.
func realPath(p string) string {
	rest := ""
	for strings.HasPrefix(p, "/") && filepath.Base(p) != ".." {
		if place, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(place, rest)
		}
		p, rest = filepath.Dir(p), filepath.Join(filepath.Base(p), rest)
	}
	return ""
}

// leadsTo follows every name these documents go by and says whether one leads to place. The links are read each time,
// so a skill added or removed counts at once.
func (d ownDocs) leadsTo(place string) bool {
	leads := func(name string) bool {
		target, err := filepath.EvalSymlinks(name)
		return err == nil && (place == target || strings.HasPrefix(place, target+"/"))
	}
	files := []string{filepath.Join(d.assistant, "AGENTS.md"), filepath.Join(d.assistant, "CLAUDE.md")}
	folders := []string{filepath.Join(d.assistant, "directions"),
		filepath.Join(d.home, ".agents", "skills"), filepath.Join(d.home, ".agents", "practices")}
	var memories []string
	configs, _ := filepath.Glob(filepath.Join(filepath.Dir(d.assistant), "profiles", "*")) // Persona's own copies
	for _, config := range append(configs, filepath.Join(d.home, ".claude"), filepath.Join(d.home, ".codex"), filepath.Join(d.home, ".gemini")) {
		for _, name := range []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"} {
			files = append(files, filepath.Join(config, name))
		}
		folders = append(folders, filepath.Join(config, "skills"))
		found, _ := filepath.Glob(filepath.Join(config, "projects", "*", "memory"))
		memories = append(memories, found...)
	}
	apps, _ := filepath.Glob(filepath.Join(d.home, ".gemini", "*", "skills"))
	folders = append(folders, apps...)
	if slices.ContainsFunc(slices.Concat(files, folders, memories), leads) {
		return true
	}
	return slices.ContainsFunc(folders, func(folder string) bool {
		entries, _ := os.ReadDir(folder)
		return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
			return e.Type()&os.ModeSymlink != 0 && leads(filepath.Join(folder, e.Name()))
		})
	})
}
