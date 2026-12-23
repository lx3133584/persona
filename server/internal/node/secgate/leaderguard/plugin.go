package leaderguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// AgyPlugin is the plugin that registers the hook for every conversation of one Antigravity CLI home, by file name.
func AgyPlugin(command string) map[string]any {
	entry := []any{map[string]any{"type": "command", "command": command, "timeout": TimeoutSeconds}}
	return map[string]any{
		"plugin.json": map[string]any{"name": agyPluginName, "version": "1.0.0"},
		"hooks.json": map[string]any{agyPluginName: map[string]any{
			"PreToolUse":    []any{map[string]any{"matcher": Tools, "hooks": entry}},
			"PreInvocation": entry, // carries the reminder, which an allowed call's answer cannot
			"Stop":          entry,
		}},
	}
}

// agyPluginName is the plugin's folder and hook group.
const agyPluginName = "persona-leader-guard"

// SyncAgy puts the plugin with command into each of the Antigravity CLI's configuration folders while one of its
// conversations is guarded, and takes it out everywhere otherwise, also for "".
func (g *Guard) SyncAgy(folders []string, command string) (err error) {
	if g == nil {
		return nil
	}
	g.plugin.Lock()
	defer g.plugin.Unlock()
	g.mu.Lock()
	closed := g.closed
	g.resync = func() {
		if err := g.SyncAgy(folders, command); err != nil {
			g.logf("leader guard: Antigravity CLI plugin: %v", err)
		}
	}
	g.mu.Unlock()
	if closed {
		return nil // the plugin is the next guard's now
	}
	if command == "" || !g.Guards(Agy) {
		return g.takeOut()
	}
	for _, gemini := range folders {
		err = errors.Join(err, g.syncPlugin(gemini, AgyPlugin(command)))
	}
	return err
}

// syncPlugin makes the plugin in the Antigravity CLI's configuration folder gemini (~/.gemini) hold files; without any
// it is takeOut. It goes only where takeOut can take it from again, and writes over nothing the guard did not make.
func (g *Guard) syncPlugin(gemini string, files map[string]any) error {
	if len(files) == 0 {
		return g.takeOut()
	}
	root, err := filepath.EvalSymlinks(gemini)
	if err != nil {
		return nil // no such home (yet)
	}
	if err := straight(root, "config", "plugins", agyPluginName); err != nil {
		return err
	}
	link, _ := os.Readlink(gemini)
	want := map[string][]byte{}
	for name, content := range files {
		b, err := json.MarshalIndent(content, "", "  ")
		if err != nil {
			return err
		}
		path := filepath.Join(root, "config", "plugins", agyPluginName, name)
		// The very bytes at their place are the guard's too when the list lost them; not where a home was moved to.
		switch was, err := contentOf(path); {
		case err != nil:
			return err
		case was != nil && !g.made(path, was) && (link != "" || !bytes.Equal(was, b)):
			return fmt.Errorf("%s is not the guard's own", path)
		case !bytes.Equal(was, b) || !g.made(path, b):
			want[path] = b
		}
	}
	for path, b := range want {
		if err := g.make(path, b); err != nil {
			return err
		}
		if err := writeFile(path, os.O_TRUNC, b); err != nil {
			return err
		}
	}
	return nil
}

// takeOut removes the plugin's files wherever the list says the guard wrote them, and the folders it needed. The list
// names places without a link, so a folder behind one by now (moved into a backup, say) is not the guard's any more.
// What is not proven to be the guard's stays, and is told of.
func (g *Guard) takeOut() (err error) {
	var done []string
	for _, line := range g.madeLines() {
		_, path, _ := strings.Cut(line, "  ")
		at := filepath.Dir(path)
		if slices.Contains(done, at) || !strings.HasSuffix(at, filepath.Join("/", "config", "plugins", agyPluginName)) {
			continue
		}
		done = append(done, at)
		st, gone := os.Lstat(at)
		if gone != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(at); err != nil || real != at || !st.IsDir() {
			g.leave(at)
			continue
		}
		for name := range AgyPlugin("") {
			err = errors.Join(err, g.remove(filepath.Join(at, name)))
		}
		g.removeFolder(at)
		_ = syscall.Rmdir(filepath.Dir(at)) // plugins and config, which others use too
		_ = syscall.Rmdir(filepath.Dir(filepath.Dir(at)))
	}
	return err
}

// remove takes away the file path when the list has it with the content it holds. Anything else there stays, and is
// told of. The guard removes no file in another way.
func (g *Guard) remove(path string) error {
	was, err := contentOf(path)
	if err != nil || was != nil && !g.made(path, was) {
		g.leave(path)
		return nil
	}
	if was == nil {
		return nil
	}
	return os.Remove(path)
}

// removeFolder takes away the folder path once it is empty. rmdir takes nothing else: no file, no link.
func (g *Guard) removeFolder(path string) {
	if err := syscall.Rmdir(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		g.leave(path)
	}
}

// straight is an error when one of the folders names, each in the one before and the first in root, is a link or a file.
// What is behind a link is not the guard's to write or to remove.
func straight(root string, names ...string) error {
	for _, name := range names {
		root = filepath.Join(root, name)
		if st, err := os.Lstat(root); err == nil && !st.IsDir() {
			return fmt.Errorf("%s is not a folder of its own", root)
		}
	}
	return nil
}

// contentOf is the content of the file path, nil when there is none; a link or a folder is an error.
func contentOf(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err == nil && !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", path)
	}
	var b []byte
	if err == nil {
		b, err = os.ReadFile(path)
	}
	if errors.Is(err, os.ErrNotExist) { // also when it went between the two
		return nil, nil
	}
	return append([]byte{}, b...), err
}

// madeFile lists the plugin files and markers the guard wrote, before it wrote them: a line for each content, the
// SHA-256 and the path, without links. It alone proves whose a file is.
const madeFile = "made"

func madeLine(path string, b []byte) string { return fmt.Sprintf("%x  %s", sha256.Sum256(b), path) }

func (g *Guard) madeLines() []string {
	b, _ := os.ReadFile(filepath.Join(g.dir, madeFile))
	return strings.Split(string(b), "\n")
}

func (g *Guard) made(path string, b []byte) bool {
	return slices.Contains(g.madeLines(), madeLine(path, b))
}

// make puts the file into the list, on a line of its own even behind one that was cut short, and reads it back.
func (g *Guard) make(path string, b []byte) error {
	list := filepath.Join(g.dir, madeFile)
	if g.made(path, b) {
		return nil
	}
	if err := writeFile(list, os.O_APPEND, []byte("\n"+madeLine(path, b)+"\n")); err != nil {
		return err
	}
	if !g.made(path, b) {
		return fmt.Errorf("%s does not take in %s", list, path)
	}
	return nil
}

// leave tells once of a path that stays because nothing proves that the guard made it.
func (g *Guard) leave(path string) {
	if _, told := g.left.LoadOrStore(path, true); !told {
		g.logf("leader guard: %s stays: it is not as the guard made it", path)
	}
}
