package darwin

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func cloneSnapshot(base *os.File, destination string) (bool, error) {
	err := unix.Fclonefileat(int(base.Fd()), unix.AT_FDCWD, destination, 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// clonefile preserves the old mode. Keep staging files owner-only.
	return true, os.Chmod(destination, 0600)
}
