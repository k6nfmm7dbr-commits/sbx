package policy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

var ErrTransitionPending = errors.New("存在未完成的访问控制变更；请查阅 recover-access 恢复指引")
var ErrFinalizationPending = errors.New("配置及策略已应用，但事务收尾未确认；请执行 recover-access finish")

const finalizationTimeout = 25 * time.Second

// The active journal points to a unique, immutable backup of the original pair
// and the guard. Ready is set only after both desired files and policy are on
// disk/in the kernel. A restart hook never waits for the outer node lock.
type nodeJournal struct {
	Backup  string
	Ready   *pairDigest `json:",omitempty"`
	Forward *pairDigest `json:",omitempty"`
}
type pairDigest struct {
	Nodes, Conf [32]byte
	Data        []dataDigest `json:",omitempty"`
}
type dataDigest struct {
	Hash   [32]byte
	Absent bool
}

// DataFile is an internal, server-selected file, never an API-supplied path.
type DataFile struct {
	Path   string
	Data   []byte
	Absent bool
}

type savedFile struct {
	Path   string
	Data   []byte
	Mode   os.FileMode
	Absent bool `json:",omitempty"`
}
type candidatePair struct{ Nodes, Conf []byte }

type nodeBackup struct {
	Nodes, Conf savedFile
	SourcesOnly bool
	Guard       string
	Data        []savedFile    `json:",omitempty"`
	Candidate   *candidatePair `json:",omitempty"`
}

func (s *Service) journalPath() string { return filepath.Join(s.appDir, "node-transition.json") }
func (s *Service) HasNodeTransition() bool {
	_, err := os.Lstat(s.journalPath())
	return !os.IsNotExist(err)
}
func (s *Service) TransitionPending() bool { return s.HasNodeTransition() || s.HasAccessTransition() }

func readSavedFile(path string) (savedFile, error) {
	b := savedFile{Path: path}
	// Atomic replacement cannot restore a link from a snapshot of its target.
	info, err := os.Lstat(path)
	if err != nil {
		return b, err
	}
	if !info.Mode().IsRegular() {
		return b, fmt.Errorf("not a regular file: %s", path)
	}
	b.Data, err = os.ReadFile(path)
	b.Mode = info.Mode().Perm()
	return b, err
}
func (b savedFile) restore() error {
	if b.Absent {
		return fsx.RemoveDurable(b.Path)
	}
	return fsx.WriteFileAtomic(b.Path, b.Data, b.Mode)
}
func saveOptional(path string) (savedFile, error) {
	b, err := readSavedFile(path)
	if os.IsNotExist(err) {
		b.Mode = 0600
		b.Absent = true
		err = nil
	}
	return b, err
}
func (b nodeBackup) dataDigests() ([]dataDigest, error) {
	var out []dataDigest
	for _, f := range b.Data {
		snap, err := saveOptional(f.Path)
		if err != nil {
			return nil, err
		}
		out = append(out, dataDigest{sha256.Sum256(snap.Data), snap.Absent})
	}
	return out, nil
}
func digest(nodeData, conf []byte) *pairDigest {
	return &pairDigest{Nodes: sha256.Sum256(nodeData), Conf: sha256.Sum256(conf)}
}

func (s *Service) saveJournal(j nodeJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return fsx.WriteFileAtomic(s.journalPath(), data, 0600)
}
func (s *Service) loadJournal(confPath string) (nodeJournal, nodeBackup, error) {
	var j nodeJournal
	var b nodeBackup
	data, err := os.ReadFile(s.journalPath())
	if err != nil {
		return j, b, err
	}
	if err = json.Unmarshal(data, &j); err != nil {
		return j, b, err
	}
	if filepath.Base(j.Backup) != j.Backup || !strings.HasPrefix(j.Backup, ".node-backup-") {
		return j, b, errors.New("invalid transaction backup name")
	}
	data, err = os.ReadFile(filepath.Join(s.appDir, j.Backup))
	if err != nil {
		return j, b, err
	}
	if err = json.Unmarshal(data, &b); err != nil {
		return j, b, err
	}
	if b.Nodes.Path != s.nodesFile || b.Conf.Path != confPath {
		return j, b, errors.New("node transaction paths changed; restore configured paths before recovery")
	}
	return j, b, nil
}
func (s *Service) verifyReady(j nodeJournal, b nodeBackup) error {
	if j.Ready == nil {
		return ErrTransitionPending
	}
	n, err := os.ReadFile(b.Nodes.Path)
	if err != nil {
		return err
	}
	conf, err := os.ReadFile(b.Conf.Path)
	if err != nil {
		return err
	}
	d := digest(n, conf)
	d.Data, err = b.dataDigests()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(d, j.Ready) {
		return errors.New("managed config pair does not match the active transaction")
	}
	return nil
}

// EnforceStartup applies a consistent pair under the same writer lock used by
// transactions. A crash between file writes leaves Ready unset and denies start.
func (s *Service) EnforceStartup(ctx context.Context, confPath string) error {
	return s.withWriter(ctx, func() error {
		if s.HasNodeTransition() {
			j, b, err := s.loadJournal(confPath)
			if err != nil {
				return err
			}
			if err = s.arm(ctx, b); err != nil {
				return err
			}
			if err = s.verifyReady(j, b); err != nil {
				return err
			}
		} else if err := s.restoreAccessTransition(ctx); err != nil {
			return err
		}
		return s.reconcileLocked(ctx, false)
	})
}

func transactionGuard(before, after []nodes.Node, sourcesOnly bool) string {
	ports := map[int64]bool{}
	add := func(n nodes.Node) {
		if p, ok := nodes.ListenPort(n); ok {
			ports[p] = true
		}
	}
	if sourcesOnly {
		for i, n := range before {
			if !reflect.DeepEqual(n, after[i]) {
				add(n)
				add(after[i])
			}
		}
	} else {
		// Even nodes without source restrictions may have paused/IP/rate rows. A
		// config-wide rewrite can alter any managed inbound, including unchanged IDs.
		for _, list := range [][]nodes.Node{before, after} {
			for _, n := range list {
				add(n)
			}
		}
	}
	return guardScript(ports)
}
func (s *Service) arm(ctx context.Context, b nodeBackup) error {
	if b.Guard == "" {
		return nil
	}
	return s.applyPrivateScript(ctx, b.Guard)
}

// ApplyNodeFiles is the shared panel/CLI commit. The caller owns the global
// node lock and has validated the candidate sing-box config. A nil conf leaves
// routing unchanged; only the sources-only API uses this path.
func (s *Service) ApplyNodeFiles(ctx context.Context, confPath string, nodeData, conf []byte, restart func(context.Context) error) error {
	return s.ApplyDataFiles(ctx, confPath, nodeData, conf, nil, nil, restart)
}

// ApplyDataFiles extends the durable node transaction to versioned rule data.
// validate runs after staged files are installed, but before startup is permitted.
func (s *Service) ApplyDataFiles(ctx context.Context, confPath string, nodeData, conf []byte, files []DataFile, validate, restart func(context.Context) error) error {
	return s.applyDataFiles(ctx, confPath, nodeData, conf, files, nil, validate, restart)
}

// ApplyDataFilesWithConfig builds and validates a replacement config after the
// rule data is installed under the guard, before allowing sing-box startup.
func (s *Service) ApplyDataFilesWithConfig(ctx context.Context, confPath string, nodeData []byte, files []DataFile, build func(context.Context) ([]byte, error), restart func(context.Context) error) error {
	return s.applyDataFiles(ctx, confPath, nodeData, nil, files, build, nil, restart)
}

func (s *Service) applyDataFiles(ctx context.Context, confPath string, nodeData, conf []byte, files []DataFile, build func(context.Context) ([]byte, error), validate, restart func(context.Context) error) error {
	var j nodeJournal
	var b nodeBackup
	installed := false
	err := s.withWriter(ctx, func() error {
		if s.TransitionPending() {
			return ErrTransitionPending
		}
		before, err := nodes.LoadToolNodesRepair(s.nodesFile)
		if err != nil {
			return err
		}
		after, err := nodes.ValidateToolNodes(nodeData)
		if err != nil {
			return err
		}
		b.SourcesOnly = conf == nil && build == nil
		if b.SourcesOnly && len(before) != len(after) {
			return errors.New("sources-only transaction changed node count")
		}
		if b.Nodes, err = readSavedFile(s.nodesFile); err != nil {
			return err
		}
		if b.Conf, err = readSavedFile(confPath); err != nil {
			return err
		}
		if len(nodes.PortConflicts(before)) != 0 {
			// A strict pre-start/reconcile cannot use the legacy pair. Save the
			// already validated replacement before touching disk or the kernel.
			if b.SourcesOnly || len(files) != 0 || build != nil || validate != nil || restart == nil {
				return errors.New("历史端口冲突须通过完整节点修改修复，不能仅修改来源或规则数据")
			}
			b.Candidate = &candidatePair{Nodes: nodeData, Conf: conf}
			j.Forward = digest(nodeData, conf)
		}
		b.Guard = transactionGuard(before, after, b.SourcesOnly && len(files) == 0)
		seen := map[string]bool{s.nodesFile: true, confPath: true, s.journalPath(): true}
		for _, f := range files {
			if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path || seen[f.Path] {
				return errors.New("invalid rule-data path")
			}
			seen[f.Path] = true
			old, err := saveOptional(f.Path)
			if err != nil {
				return err
			}
			b.Data = append(b.Data, old)
		}

		f, err := os.CreateTemp(s.appDir, ".node-backup-")
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			_ = os.Remove(f.Name())
			return err
		}
		data, err := json.Marshal(b)
		if err == nil {
			err = fsx.WriteFileAtomic(f.Name(), data, 0600)
		}
		if err != nil {
			_ = os.Remove(f.Name())
			return err
		}
		j.Backup = filepath.Base(f.Name())
		if err = s.saveJournal(j); err != nil {
			// Atomic write can fail after rename: never discard a possibly named backup.
			if !s.HasNodeTransition() {
				_ = os.Remove(f.Name())
			}
			return err
		}
		if err = s.arm(ctx, b); err != nil {
			return err
		}
		installed = true
		for i, f := range files {
			if err := (savedFile{Path: f.Path, Data: f.Data, Mode: b.Data[i].Mode, Absent: f.Absent}).restore(); err != nil {
				return err
			}
		}
		if build != nil {
			conf, err = build(ctx)
			if err != nil {
				return err
			}
			if len(conf) == 0 {
				return errors.New("empty sing-box configuration candidate")
			}
		}
		if validate != nil {
			if err := validate(ctx); err != nil {
				return err
			}
		}
		if b.SourcesOnly {
			conf = b.Conf.Data
		} else if err = fsx.WriteFileAtomic(confPath, conf, b.Conf.Mode); err != nil {
			return err
		}
		if err = fsx.WriteFileAtomic(s.nodesFile, nodeData, b.Nodes.Mode); err != nil {
			return err
		}
		if err = s.reconcileLocked(ctx, false); err != nil {
			return err
		}
		j.Ready = digest(nodeData, conf)
		for _, f := range files {
			j.Ready.Data = append(j.Ready.Data, dataDigest{sha256.Sum256(f.Data), f.Absent})
		}
		if err := s.verifyReady(j, b); err != nil {
			return err
		}
		return s.saveJournal(j)
	})
	if err == nil && !b.SourcesOnly {
		err = restartNode(ctx, restart)
	}
	if err != nil {
		if j.Forward != nil && s.HasNodeTransition() {
			return fmt.Errorf("历史端口冲突不能回滚；已保留待确认候选，请执行 recover-access forward: %w", err)
		}
		if !installed {
			return err
		}
		rbCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if rbErr := s.rollbackNodeFiles(rbCtx, j, b, restart); rbErr != nil {
			return fmt.Errorf("节点变更失败且回滚未确认，事务备份和隔离保留: %w", errors.Join(err, rbErr))
		}
		return fmt.Errorf("节点变更失败，已恢复原配置和策略: %w", err)
	}
	if err := s.finishNodeTransition(ctx, j, b); err != nil {
		return fmt.Errorf("%w: %w", ErrFinalizationPending, err)
	}
	return nil
}

func restartNode(ctx context.Context, restart func(context.Context) error) error {
	if restart == nil {
		return errors.New("未提供节点重启函数")
	}
	return restart(ctx)
}

func (s *Service) finishNodeTransition(ctx context.Context, j nodeJournal, b nodeBackup) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizationTimeout)
	defer cancel()
	err := s.withWriter(ctx, func() error {
		if err := s.verifyReady(j, b); err != nil {
			return err
		}
		if b.Guard != "" {
			if err := s.applyPrivateScript(ctx, clearGuardScript); err != nil {
				return err
			}
		}
		if err := fsx.RemoveDurable(s.journalPath()); err != nil {
			return err
		}
		// 日志持久移除后才不可回滚；清理失败不能把成功提交误报为待恢复。
		if !b.SourcesOnly && sha256.Sum256(b.Nodes.Data) != j.Ready.Nodes {
			s.cleanupCommittedPolicies(ctx, b.Nodes, j.Ready.Nodes)
		}
		_ = os.Remove(filepath.Join(s.appDir, j.Backup))
		return nil
	})
	return err
}

// 仅删除严格验证的旧清单与已提交清单的差集。证据不完整时宁可保留。
func (s *Service) cleanupCommittedPolicies(ctx context.Context, old savedFile, committed [32]byte) {
	before, err := nodes.ValidateToolNodes(old.Data)
	if err != nil {
		return
	}
	data, err := os.ReadFile(old.Path)
	if err != nil || sha256.Sum256(data) != committed {
		return
	}
	after, err := nodes.ValidateToolNodes(data)
	if err != nil {
		return
	}
	alive := make(map[string]bool, len(after))
	for _, n := range after {
		alive[nodes.IDString(n)] = true
	}
	for _, n := range before {
		id := nodes.IDString(n)
		if !alive[id] {
			if _, err := s.db.ExecContext(ctx, "DELETE FROM node_policy WHERE node_id=?", id); err != nil {
				slog.Warn("清理已提交删除的节点策略失败", "node", id, "err", err)
			}
		}
	}
}

func (s *Service) rollbackNodeFiles(ctx context.Context, j nodeJournal, b nodeBackup, restart func(context.Context) error) error {
	if err := s.withWriter(ctx, func() error {
		// Re-arm first in case an earlier guard deletion succeeded despite an error.
		if err := s.arm(ctx, b); err != nil {
			return err
		}
		if _, err := nodes.ValidateToolNodes(b.Nodes.Data); err != nil {
			return fmt.Errorf("原节点备份不能通过严格校验，隔离保持；如有待确认候选，请执行 recover-access forward: %w", err)
		}
		j.Ready = nil
		if err := s.saveJournal(j); err != nil {
			return err
		}
		if !b.SourcesOnly {
			if err := b.Conf.restore(); err != nil {
				return err
			}
		}
		if err := b.Nodes.restore(); err != nil {
			return err
		}
		for _, f := range b.Data {
			if err := f.restore(); err != nil {
				return err
			}
		}
		if err := s.reconcileLocked(ctx, false); err != nil {
			return err
		}
		j.Ready = digest(b.Nodes.Data, b.Conf.Data)
		for _, f := range b.Data {
			j.Ready.Data = append(j.Ready.Data, dataDigest{sha256.Sum256(f.Data), f.Absent})
		}
		if err := s.verifyReady(j, b); err != nil {
			return err
		}
		return s.saveJournal(j)
	}); err != nil {
		return err
	}
	if !b.SourcesOnly {
		if err := restartNode(ctx, restart); err != nil {
			return err
		}
	}
	return s.finishNodeTransition(ctx, j, b)
}

// RecoverNodeFiles restores ONLY the journal-selected backup, under the outer
// node lock. Legacy shared backups are never considered when a journal exists.
func (s *Service) RecoverNodeFiles(ctx context.Context, confPath string, sourcesOnly bool, restart func(context.Context) error) error {
	j, b, err := s.loadJournal(confPath)
	if err != nil {
		return err
	}
	if b.SourcesOnly != sourcesOnly {
		return errors.New("恢复类型与当前事务不符，隔离保持")
	}
	return s.rollbackNodeFiles(ctx, j, b, restart)
}

// ResumeNodeFiles is manual recovery under the global node lock. With forward
// set, use only the journal-bound duplicate-port repair candidate. Otherwise,
// confirm the exact already-ready disk pair and retry reconciliation/startup.
func (s *Service) ResumeNodeFiles(ctx context.Context, confPath string, forward bool, checkConfig func(context.Context) error, restart func(context.Context) error) error {
	var j nodeJournal
	var b nodeBackup
	if err := s.withWriter(ctx, func() error {
		var err error
		j, b, err = s.loadJournal(confPath)
		if err != nil {
			return err
		}
		if err = s.arm(ctx, b); err != nil {
			return err
		}
		if forward {
			c := b.Candidate
			if c == nil || j.Forward == nil || !reflect.DeepEqual(j.Forward, digest(c.Nodes, c.Conf)) || b.SourcesOnly || len(b.Data) != 0 {
				return errors.New("没有可验证的前滚候选，隔离保持")
			}
			if _, err = nodes.ValidateToolNodes(c.Nodes); err != nil {
				return err
			}
			j.Ready = nil
			if err = s.saveJournal(j); err != nil {
				return err
			}
			if err = (savedFile{Path: b.Conf.Path, Data: c.Conf, Mode: b.Conf.Mode}).restore(); err != nil {
				return err
			}
			if err = (savedFile{Path: b.Nodes.Path, Data: c.Nodes, Mode: b.Nodes.Mode}).restore(); err != nil {
				return err
			}
			j.Ready = j.Forward
		}
		if err = s.verifyReady(j, b); err != nil {
			return err
		}
		if _, err = nodes.LoadToolNodesStrict(s.nodesFile); err != nil {
			return err
		}
		if checkConfig == nil {
			return errors.New("未提供 sing-box 配置校验")
		}
		if err = checkConfig(ctx); err != nil {
			return err
		}
		if err = s.reconcileLocked(ctx, false); err != nil {
			return err
		}
		return s.saveJournal(j)
	}); err != nil {
		return fmt.Errorf("未确认恢复，隔离保持: %w", err)
	}
	if !b.SourcesOnly {
		if err := restartNode(ctx, restart); err != nil {
			return fmt.Errorf("恢复节点重启失败，隔离保持: %w", err)
		}
	}
	return s.finishNodeTransition(ctx, j, b)
}
