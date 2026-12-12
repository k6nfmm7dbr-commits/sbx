package policy

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
)

// LockWriter serializes policy/guard writes between the panel and pre-start
// helper. Lock order is node lock → runMu → writer lock. In particular, no
// caller may retain the writer lock while invoking the service manager.
func LockWriter(ctx context.Context, appDir string) (*os.File, error) {
	return fsx.Lock(ctx, filepath.Join(appDir, ".policy-writer.lock"))
}

func (s *Service) withWriter(ctx context.Context, fn func() error) error {
	if !s.runMu.TryLock() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
			if s.runMu.TryLock() {
				break
			}
		}
	}
	defer s.runMu.Unlock()
	lock, err := LockWriter(ctx, s.appDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	return fn()
}

// applyPrivateScript passes the command its own immutable input rather than
// the mutable diagnostic policy.nft. The caller holds the writer lock.
func (s *Service) applyPrivateScript(ctx context.Context, script string) error {
	f, err := os.CreateTemp(s.appDir, ".nft-apply-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(script)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return s.applyAccessScript(ctx, f.Name())
}
