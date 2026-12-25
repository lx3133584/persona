package procinfo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// DarwinArgv is the arguments in KERN_PROCARGS2 data, which contains argc, the executable path and padding, followed by
// exactly argc NUL-terminated arguments. Never parse the environment after them.
func DarwinArgv(data []byte) ([]string, error) {
	invalid := errors.New("incomplete process arguments")
	if len(data) < 4 {
		return nil, invalid
	}
	argc := int(binary.NativeEndian.Uint32(data[:4]))
	if argc < 1 || argc > len(data)-4 {
		return nil, invalid
	}
	data = data[4:]
	end := bytes.IndexByte(data, 0)
	if end < 1 {
		return nil, invalid
	}
	data = bytes.TrimLeft(data[end:], "\x00")
	args := make([]string, 0, argc)
	for range argc {
		end = bytes.IndexByte(data, 0)
		if end < 0 {
			return nil, invalid
		}
		args = append(args, string(data[:end]))
		data = data[end+1:]
	}
	return args, nil
}

// DarwinExecPath is the executable path of KERN_PROCARGS2: the file the kernel ran, kept ahead of the arguments.
// A process that renames itself rewrites only its arguments (Node.js's process.title: Paseo's supervisor is "Paseo
// Supervisor", which is also what `ps -o comm=` shows), so this still says what it runs.
func DarwinExecPath(data []byte) (string, error) {
	if len(data) < 4 {
		return "", errors.New("incomplete process arguments")
	}
	data = data[4:]
	end := bytes.IndexByte(data, 0)
	if end < 1 {
		return "", errors.New("incomplete process arguments")
	}
	return string(data[:end]), nil
}

// DarwinEnviron is the environment in macOS's KERN_PROCARGS2 data as Linux's /proc/<pid>/environ holds it
// (NAME=value strings, each ending in a NUL): the strings after the executable path and the argc arguments, up to the
// first empty one. The kernel's own strings (executable_file=…, ptr_munge=…) follow after padding and are not the
// environment. Only the Claude and Codex scans read it, for their own processes (readProcEnviron); it is never logged.
func DarwinEnviron(data []byte) (string, error) {
	invalid := errors.New("incomplete process arguments")
	if len(data) < 4 {
		return "", invalid
	}
	argc := int(binary.NativeEndian.Uint32(data[:4]))
	if argc < 1 || argc > len(data)-4 {
		return "", invalid
	}
	data = data[4:]
	end := bytes.IndexByte(data, 0)
	if end < 1 {
		return "", invalid
	}
	data = bytes.TrimLeft(data[end:], "\x00")
	for range argc {
		if end = bytes.IndexByte(data, 0); end < 0 {
			return "", invalid
		}
		data = data[end+1:]
	}
	var env strings.Builder
	for {
		end = bytes.IndexByte(data, 0)
		if end <= 0 { // the first empty string, or the end of the data
			return env.String(), nil
		}
		env.Write(data[:end+1])
		data = data[end+1:]
	}
}
