package nodes

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
)

func LockPath() string {
	if p := os.Getenv("SBX_LOCK"); p != "" {
		return p
	}
	return "/run/lock/sbx.lock"
}

func Lock(ctx context.Context) (*os.File, error) { return fsx.Lock(ctx, LockPath()) }

// InheritedLock checks shell FD 9 against the configured lock inode and takes
// or confirms the flock on that same open file description. The caller must not
// unlock or close the shell's descriptor; the parent holds it across commands.
func InheritedLock() (bool, error) {
	if os.Getenv("SBX_LOCK_HELD") == "" {
		return false, nil
	}
	want, err := os.Lstat(LockPath())
	if err != nil {
		return false, err
	}
	var fdstat syscall.Stat_t
	st, ok := want.Sys().(*syscall.Stat_t)
	if !ok || !want.Mode().IsRegular() || syscall.Fstat(9, &fdstat) != nil || st.Dev != fdstat.Dev || st.Ino != fdstat.Ino {
		return false, fmt.Errorf("SBX_LOCK_HELD requires the shared node lock on inherited FD 9")
	}
	if err := syscall.Flock(9, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, fmt.Errorf("inherited node lock: %w", err)
	}
	syscall.CloseOnExec(9)
	return true, nil
}
