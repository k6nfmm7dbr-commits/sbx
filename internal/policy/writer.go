package policy

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
)

// LockWriter serializes policy/guard writes between the panel and pre-start
// helper. Lock order is node lock → runMu → writer lock. In particular, no
// caller may retain the writer lock while invoking the service manager.
func LockWriter(ctx context.Context, appDir string) (*os.File, error) {
	return fsx.Lock(ctx, filepath.Join(appDir, ".policy-writer.lock"))
}

// writerMutex 的零值可用。状态查询和策略写入必须共用同一把锁。
type writerMutex struct {
	once sync.Once
	held chan struct{}
}

func (m *writerMutex) lockContext(ctx context.Context) error {
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	select {
	case m.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *writerMutex) Lock()   { _ = m.lockContext(context.Background()) }
func (m *writerMutex) Unlock() { <-m.held }

func (s *Service) withWriter(ctx context.Context, fn func() error) error {
	if err := s.runMu.lockContext(ctx); err != nil {
		return err
	}
	defer s.runMu.Unlock()
	lock, err := LockWriter(ctx, s.appDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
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
