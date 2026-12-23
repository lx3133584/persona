package ossandbox

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

const terminalsDir = "/dev/pts"

// openTerminals opens what is at /dev/pts and returns its device number, which every mount of a devpts has to itself. A
// directory that is no devpts is refused.
func openTerminals() (*os.File, uint64, error) {
	fd, err := unix.Open(terminalsDir, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("open %s: %w", terminalsDir, err)
	}
	dir := os.NewFile(uintptr(fd), terminalsDir)
	var fs unix.Statfs_t
	var st unix.Stat_t
	if err := errors.Join(unix.Fstatfs(fd, &fs), unix.Fstat(fd, &st)); err != nil {
		dir.Close()
		return nil, 0, fmt.Errorf("check %s: %w", terminalsDir, err)
	}
	if fs.Type != unix.DEVPTS_SUPER_MAGIC {
		dir.Close()
		return nil, 0, fmt.Errorf("%s is not a devpts", terminalsDir)
	}
	return dir, st.Dev, nil
}

// sharedTerminals identifies this process's own terminals, those of everything the user runs; 0 when it cannot.
func sharedTerminals() uint64 {
	dir, device, err := openTerminals()
	if err != nil {
		return 0
	}
	dir.Close()
	return device
}

// ownTerminals opens /dev/pts when it is known to be this process's alone, and says why when it is not: only a devpts
// other than the shared one, in which nothing has opened a terminal yet, is. What it returns is the directory it
// checked, whatever is at that path later.
func ownTerminals(shared uint64) (*os.File, error) {
	dir, device, err := openTerminals()
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	switch {
	case shared == 0:
		err = errors.New("the node could not identify the terminals this computer shares")
	case device == shared:
		err = fmt.Errorf("%s is the one this computer shares, and no outer wrapper gave agy its own", terminalsDir)
	case err == nil && slices.ContainsFunc(names, func(name string) bool { return name != "ptmx" }):
		err = fmt.Errorf("%s already holds a terminal of another process", terminalsDir)
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}
