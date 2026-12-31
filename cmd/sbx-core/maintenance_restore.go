package main

import (
	"errors"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/backup"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"os"
	"path/filepath"
	"strings"
)

func restoreOffline(id, scope string) error {
	locked, e := nodes.InheritedLock()
	if e != nil || !locked || os.Geteuid() != 0 {
		return errors.New("仅允许通过 sbx --restore 在维护锁下执行")
	}
	names, e := filepath.Glob("/proc/[0-9]*/comm")
	if e != nil || len(names) == 0 {
		return errors.New("无法确认进程已退出")
	}
	for _, path := range names {
		if path == fmt.Sprintf("/proc/%d/comm", os.Getpid()) {
			continue
		}
		b, e := os.ReadFile(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		switch strings.TrimSpace(string(b)) {
		case "sing-box", "sbx-core":
			return errors.New("检测到 sing-box 或 sbx-core 仍在运行")
		}
	}
	return backup.Restore(id, scope)
}
