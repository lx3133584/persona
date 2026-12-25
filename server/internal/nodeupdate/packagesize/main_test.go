package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/nodeupdate"
)

// sparse makes a file of size bytes that takes no room on the disk.
func sparse(t *testing.T, name string, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunStopsABuildOverTheBudget(t *testing.T) {
	small := sparse(t, "personad-linux-amd64", nodeupdate.LegacyMaxSize)
	older := sparse(t, "personad-linux-arm64", nodeupdate.LegacyMaxSize+1)
	big := sparse(t, "personad-darwin-arm64", nodeupdate.PackageBudget+1)
	for _, tc := range []struct {
		name  string
		files []string
		code  int
		errs  string
	}{
		{"fits every node", []string{small}, 0, ""},
		{"older nodes refuse it", []string{small, older}, 0, "warning: " + older},
		{"one over the budget among others", []string{big, small}, 1, big + ": 384.1 MB is over the 384 MB budget"},
		{"a missing file", []string{small, filepath.Join(t.TempDir(), "gone")}, 1, "no such file"},
		{"a directory", []string{t.TempDir()}, 1, "is not a file"},
		{"no file", nil, 2, "usage:"},
	} {
		var out, errs bytes.Buffer
		if code := run(tc.files, &out, &errs); code != tc.code || !strings.Contains(errs.String(), tc.errs) || tc.errs == "" && errs.Len() > 0 {
			t.Errorf("%s: exit %d, stderr %q; want %d, %q", tc.name, code, errs.String(), tc.code, tc.errs)
		}
		if slices.Contains(tc.files, small) && !strings.Contains(out.String(), small+": 268435456 bytes (256 MB)") {
			t.Errorf("%s: sizes printed: %q", tc.name, out.String())
		}
	}
}
