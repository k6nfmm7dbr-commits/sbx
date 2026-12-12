package traffic

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireCollectFileLockHonorsCancellation(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "collect.lock")
	t.Setenv("SBX_COLLECT_LOCK", lockPath)

	first, err := acquireCollectFileLock(context.Background(), filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if second, err := acquireCollectFileLock(ctx, filepath.Join(t.TempDir(), "other.db")); err == nil {
		_ = second.Close()
		t.Fatal("持锁期间第二次获取应阻塞并遵守 context deadline")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("预期 context deadline exceeded，实得 %v", err)
	}
}
