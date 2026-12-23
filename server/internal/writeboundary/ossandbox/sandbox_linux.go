package ossandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

type landlockRuleset struct {
	handled uint64
}

type landlockPath struct {
	allowed uint64
	fd      int32
}

// Restrict the thread immediately before exec. On success the new program has
// one confined thread, and all its subsequently created threads inherit it.
// Under terminals, unless nil, it may write to and control the devices that are there, and nothing else.
func replaceWithRestrictedProcess(roots []string, terminals *os.File, argv []string) error {
	executable, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return fmt.Errorf("query Landlock: %w", errno)
	}
	// ABI 3 is the first version that can mediate truncation on open.
	if abi < 3 {
		return errors.New("assistant write sandbox requires Landlock ABI 3 or newer")
	}
	access := uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE | unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER |
		unix.LANDLOCK_ACCESS_FS_TRUNCATE)
	if abi >= 5 {
		access |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	rules := landlockRuleset{handled: access}
	rulesFD, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&rules)), unsafe.Sizeof(rules), 0)
	if errno != 0 {
		return fmt.Errorf("create Landlock ruleset: %w", errno)
	}
	defer unix.Close(int(rulesFD))
	for _, root := range roots {
		if err := addLandlockPath(rulesFD, root, access, unix.O_DIRECTORY); err != nil {
			return err
		}
	}
	device := access & (unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV)
	for _, path := range []string{"/dev/null", "/dev/tty"} {
		if err := addLandlockPath(rulesFD, path, device, 0); err != nil {
			return err
		}
	}
	if terminals != nil {
		defer terminals.Close()
		if err := addLandlockRule(rulesFD, int(terminals.Fd()), device); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prepare Landlock: %w", err)
	}
	_, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rulesFD, 0, 0)
	if errno != 0 {
		return fmt.Errorf("activate Landlock: %w", errno)
	}
	return unix.Exec(executable, argv, os.Environ())
}

func addLandlockPath(rulesFD uintptr, path string, access uint64, flags int) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW|flags, 0)
	if err != nil {
		return fmt.Errorf("open assistant sandbox path: %w", err)
	}
	defer unix.Close(fd)
	return addLandlockRule(rulesFD, fd, access)
}

func addLandlockRule(rulesFD uintptr, fd int, access uint64) error {
	rule := landlockPath{allowed: access, fd: int32(fd)}
	_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rulesFD, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
	if errno != 0 {
		return fmt.Errorf("add Landlock writable path: %w", errno)
	}
	return nil
}
