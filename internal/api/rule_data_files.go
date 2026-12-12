package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

const (
	provinceRuleFile        = policy.ProvinceSnapshotFilename
	provinceExpectationFile = policy.ProvinceExpectationFilename
	previousServiceState    = "上次应用前的本地状态"
	// Limit the aggregate generation, not just individual source files. The
	// transaction writes a durable backup in addition to our rollback record.
	maxRuleGeneration = 16 << 20
	maxRuleArchive    = 24 << 20
	maxRuleConfig     = 16 << 20
)

type ruleDataDigest struct {
	Absent bool
	Hash   [sha256.Size]byte
}

func ruleDigest(b []byte) ruleDataDigest {
	return ruleDataDigest{Absent: b == nil, Hash: sha256.Sum256(b)}
}

type ruleDataReplacement struct {
	name       string // fixed artifact or a catalog filename, never supplied by HTTP
	before     ruleDataDigest
	data       []byte // nil means delete
	verifyOnly bool
}

type ruleDataUndo struct {
	Name       string
	Before     []byte
	After      ruleDataDigest
	VerifyOnly bool `json:",omitempty"`
}

type ruleDataArchive struct {
	Generation string `json:",omitempty"`
	Active     string // province commit or historical service apply record
	Previous   string
	Files      []ruleDataUndo
}

type ruleDataStamp struct {
	Nodes, Conf, Archive ruleDataDigest
}

type ruleDataPaths struct {
	app, conf, nodes, services string
}

func (s *Server) ruleDataPaths() (ruleDataPaths, error) {
	st := s.nodeStore()
	var p ruleDataPaths
	var err error
	if p.app, err = filepath.Abs(st.AppDir); err != nil {
		return p, err
	}
	if p.nodes, err = filepath.Abs(st.NodesPath()); err != nil {
		return p, err
	}
	// Policy's journal uses the configured config path verbatim for recovery.
	p.conf = st.SBConf
	if p.services, err = filepath.Abs(ruleset.Dir(p.conf)); err != nil {
		return p, err
	}
	if st, err := os.Lstat(p.services); err == nil && !st.IsDir() {
		return p, errors.New("rulesets path is not a real directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	return p, nil
}

func (p ruleDataPaths) archive(kind string) string {
	return filepath.Join(p.app, ".rule-data-"+kind+".json")
}

func (p ruleDataPaths) target(kind, name string) (string, error) {
	if kind == ruleProvinces && (name == provinceRuleFile || name == provinceExpectationFile) {
		return filepath.Join(p.app, name), nil
	}
	if kind == ruleServices && filepath.Base(name) == name {
		for _, suffix := range []string{".json", ".sbx-upstream"} {
			if n, ok := strings.CutSuffix(name, suffix); ok && ruleset.Known(n) {
				// A newly added operator list takes precedence over a managed candidate.
				if _, err := os.Lstat(ruleset.ListPath(p.services, n)); err == nil {
					return "", errRuleDataConflict
				} else if !errors.Is(err, os.ErrNotExist) {
					return "", err
				}
				return filepath.Join(p.services, name), nil
			}
		}
	}
	return "", errors.New("invalid archived rule filename")
}

// Only regular files are accepted. In particular do not follow an override
// symlink or block waiting for a FIFO while holding the shared writer lock.
func readRuleDataFile(path string, max int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > int64(max) {
		return nil, errors.New("invalid or oversized rule data file")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if len(b) > max {
		return nil, errors.New("oversized rule data file")
	}
	return b, err
}

func (p ruleDataPaths) pair() ([]byte, []byte, []nodes.Node, error) {
	n, err := readRuleDataFile(p.nodes, maxRuleConfig)
	if err != nil {
		return nil, nil, nil, err
	}
	list, err := nodes.ValidateToolNodes(n)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := readRuleDataFile(p.conf, maxRuleConfig)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(c) == 0 || !json.Valid(c) {
		return nil, nil, nil, errors.New("sing-box configuration is missing or invalid")
	}
	return n, c, list, nil
}

func (p ruleDataPaths) province() (*geo.ProvinceSnapshot, error) {
	g, err := geo.LoadProvinceSnapshot(filepath.Join(p.app, provinceRuleFile))
	if errors.Is(err, os.ErrNotExist) {
		return geo.EmbeddedProvinceSnapshot()
	}
	return g, err
}

func (p ruleDataPaths) loadArchive(kind string) (ruleDataArchive, ruleDataDigest, error) {
	var a ruleDataArchive
	b, err := readRuleDataFile(p.archive(kind), maxRuleArchive)
	if err != nil || b == nil {
		return a, ruleDigest(b), err
	}
	if len(b) < sha256.Size {
		return a, ruleDataDigest{}, errors.New("truncated rollback record")
	}
	body := b[sha256.Size:]
	if [sha256.Size]byte(b[:sha256.Size]) != sha256.Sum256(body) {
		return a, ruleDataDigest{}, errors.New("rollback record checksum mismatch")
	}
	if err = json.Unmarshal(body, &a); err != nil {
		return a, ruleDataDigest{}, err
	}
	if (len(a.Files) > 0) != (a.Previous != "") {
		return a, ruleDataDigest{}, errors.New("incomplete rollback record")
	}
	return a, ruleDigest(b), nil
}

func encodeRuleDataArchive(a ruleDataArchive) ([]byte, error) {
	body, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	if len(body)+sha256.Size > maxRuleArchive {
		return nil, errors.New("rollback record size limit exceeded")
	}
	sum := sha256.Sum256(body)
	return append(sum[:], body...), nil
}

// Matching the installed bytes also prevents revert from overwriting a later
// operator edit or undoing a newly added manual list.
func (p ruleDataPaths) archiveMatches(kind string, a ruleDataArchive) (bool, error) {
	seen := make(map[string]bool, len(a.Files))
	for _, f := range a.Files {
		if seen[f.Name] {
			return false, errors.New("duplicate filename in rollback record")
		}
		seen[f.Name] = true
		path, err := p.target(kind, f.Name)
		if errors.Is(err, errRuleDataConflict) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		data, err := readRuleDataFile(path, maxRuleGeneration)
		if err != nil {
			return false, err
		}
		if f.After != ruleDigest(data) {
			return false, nil
		}
	}
	return true, nil
}

func (p ruleDataPaths) view(kind string) (ruleDataView, ruleDataArchive, ruleDataDigest, error) {
	a, stamp, err := p.loadArchive(kind)
	v := ruleDataView{}
	if err != nil {
		return v, a, stamp, err
	}
	matches, err := p.archiveMatches(kind, a)
	if err != nil {
		return v, a, stamp, err
	}
	if kind == ruleProvinces {
		g, err := p.province()
		if err != nil {
			return v, a, stamp, err
		}
		v.Active = g.Metadata().SourceCommit
	} else {
		// The old writer stamped a rollback with an unverified previous label.
		// Only claim a historical apply if this is a new archive or a legacy
		// archive known to have been written by apply (not rollback).
		if a.Generation != "" || len(a.Files) != 0 {
			v.LastApplied = a.Active
		}
	}
	if matches && a.Previous != "" && (kind != ruleProvinces || a.Active == v.Active) {
		v.Previous = a.Previous
		if kind == ruleServices {
			v.Previous = previousServiceState
		}
		// The checksum binds the confirmation to these exact undo bytes and
		// their generation, even when two versions have the same display label.
		v.RollbackToken = fmt.Sprintf("%x", stamp.Hash)
	}
	return v, a, stamp, nil
}

func (p ruleDataPaths) checkFiles(kind string, files []ruleDataReplacement) error {
	for _, f := range files {
		path, err := p.target(kind, f.name)
		if err != nil {
			return err
		}
		data, err := readRuleDataFile(path, maxRuleGeneration)
		if err != nil {
			return err
		}
		if ruleDigest(data) != f.before {
			return fmt.Errorf("%w: %s", errRuleDataConflict, f.name)
		}
	}
	return nil
}
