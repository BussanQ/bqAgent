//go:build !windows

package privatefile

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func TryLockFile(file *os.File, exclusive bool) error {
	defer runtime.KeepAlive(file)
	kind := unix.LOCK_SH
	if exclusive {
		kind = unix.LOCK_EX
	}
	err := unix.Flock(int(file.Fd()), kind|unix.LOCK_NB)
	for errors.Is(err, unix.EINTR) {
		err = unix.Flock(int(file.Fd()), kind|unix.LOCK_NB)
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return ErrLockBusy
	}
	return err
}
