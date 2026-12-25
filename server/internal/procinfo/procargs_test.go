package procinfo

import (
	"encoding/binary"
	"strings"
	"testing"
)

// procargs builds KERN_PROCARGS2 data as macOS lays it out: argc, the executable path, padding, the arguments, the
// environment, padding, then the kernel's own strings.
func procargs(argv, env []string) []byte {
	b := binary.NativeEndian.AppendUint32(nil, uint32(len(argv)))
	b = append(b, "/usr/local/bin/tool\x00\x00\x00\x00"...)
	for _, s := range append(append([]string{}, argv...), env...) {
		b = append(b, s...)
		b = append(b, 0)
	}
	return append(b, "\x00\x00\x00ptr_munge=0x1\x00executable_file=0x2,0x3\x00\x00"...)
}

// The environment is what follows the arguments up to the padding, NUL-terminated as /proc/<pid>/environ; the
// kernel's own strings after it are not part of it, and an empty argument does not end the arguments early.
func TestDarwinEnviron(t *testing.T) {
	env, err := DarwinEnviron(procargs([]string{"claude", "", "--resume"}, []string{"CLAUDE_CONFIG_DIR=/p/a", "HOME=/h"}))
	if err != nil || env != "CLAUDE_CONFIG_DIR=/p/a\x00HOME=/h\x00" {
		t.Fatalf("environ = %q, %v", env, err)
	}
	if env, err := DarwinEnviron(procargs([]string{"claude"}, nil)); err != nil || env != "" {
		t.Fatalf("no environment = %q, %v", env, err)
	}
	full := procargs([]string{"claude", "--resume"}, []string{"A=1"})
	for _, cut := range [][]byte{nil, full[:3], full[:12], full[:28]} { // short, no path end, arguments cut off
		if _, err := DarwinEnviron(cut); err == nil {
			t.Fatalf("no error for %q", cut)
		}
	}
	if _, err := DarwinEnviron(binary.NativeEndian.AppendUint32(nil, 0)); err == nil {
		t.Fatal("no error for argc 0")
	}
}

func TestDarwinArgvDoesNotReadEnvironmentOrLoseBoundaries(t *testing.T) {
	args := []string{"/usr/bin/codex", "resume", "--remote", "unix:///tmp/a path.sock", "session"}
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, uint32(len(args)))
	data = append(data, []byte("/usr/bin/codex\x00\x00")...)
	data = append(data, []byte(strings.Join(args, "\x00")+"\x00SECRET=synthetic\x00")...)
	got, err := DarwinArgv(data)
	if err != nil || strings.Join(got, "|") != strings.Join(args, "|") {
		t.Fatalf("kernel argument boundaries lost: %+v %v", got, err)
	}
	for _, bad := range [][]byte{nil, data[:3], data[:8], data[:len(data)-20]} {
		if _, err := DarwinArgv(bad); err == nil {
			t.Fatal("truncated kernel arguments accepted")
		}
	}
}
