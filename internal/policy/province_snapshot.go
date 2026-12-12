package policy

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
)

// These two files are staged atomically with the same node transaction journal.
const ProvinceSnapshotFilename = "province-ipv4.snapshot"
const ProvinceExpectationFilename = "ip-provinces-active.expected.json"

var errProvinceUnavailable = errors.New("活动省份数据不可用")

func EncodeProvinceExpectation(snapshot *geo.ProvinceSnapshot) ([]byte, error) {
	if snapshot == nil || !snapshot.Metadata().Verified {
		return nil, errors.New("cannot record an unverified province snapshot")
	}
	return json.Marshal(snapshot.Metadata())
}

func readProvinceState(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var st syscall.Stat_t
	if err = syscall.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0022 != 0 || st.Uid != uint32(os.Geteuid()) || st.Size < 1 || st.Size > max {
		return nil, fmt.Errorf("invalid province state file: %s", filepath.Base(path))
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(b)) != st.Size {
		err = errors.New("province state changed during read")
	}
	return b, err
}

// Pre-marker rule-data installs tracked their active revision in this archive.
// Consult it only when both files are missing. Never use its undo bytes as the
// active dataset. New writes/removals are tracked by the expectation marker.
func (s *Service) legacyProvinceAbsence(embedded *geo.ProvinceSnapshot) error {
	b, err := readProvinceState(filepath.Join(s.appDir, ".rule-data-provinces.json"), 24<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var a struct {
		Active string
		Files  []struct {
			Name  string
			After struct{ Absent bool }
		}
	}
	if len(b) <= sha256.Size || [sha256.Size]byte(b[:sha256.Size]) != sha256.Sum256(b[sha256.Size:]) || json.Unmarshal(b[sha256.Size:], &a) != nil || a.Active == "" {
		return errors.New("invalid legacy province archive")
	}
	for _, f := range a.Files {
		if f.Name == ProvinceSnapshotFilename && !f.After.Absent {
			return errors.New("legacy archive expects an external snapshot")
		}
	}
	if a.Active != embedded.Metadata().SourceCommit {
		return fmt.Errorf("legacy archive expects revision %s", a.Active)
	}
	return nil
}

// ProvinceSnapshot is read-only. Under the writer lock, enforcement can also
// persist the expectation for a validated pre-marker external installation.
func (s *Service) ProvinceSnapshot() (*geo.ProvinceSnapshot, error) {
	return s.activeProvinceSnapshot(false)
}

func (s *Service) activeProvinceSnapshot(migrate bool) (*geo.ProvinceSnapshot, error) {
	fail := func(err error) (*geo.ProvinceSnapshot, error) {
		return nil, fmt.Errorf("%w: %v", errProvinceUnavailable, err)
	}
	path := filepath.Join(s.appDir, ProvinceExpectationFilename)
	b, err := readProvinceState(path, 8192)
	unmarked := errors.Is(err, os.ErrNotExist)
	var expected geo.DataMetadata
	if !unmarked {
		if err != nil {
			return fail(err)
		}
		if err = json.Unmarshal(b, &expected); err != nil || !expected.Verified {
			return fail(errors.New("活动省份数据期望记录损坏"))
		}
	}
	snapshot, err := s.provinceLoader.Load(filepath.Join(s.appDir, ProvinceSnapshotFilename))
	if errors.Is(err, os.ErrNotExist) && unmarked {
		snapshot, err = geo.EmbeddedProvinceSnapshot()
		if err == nil {
			err = s.legacyProvinceAbsence(snapshot)
		}
		if err != nil {
			return fail(err)
		}
		return snapshot, nil
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("缺少活动省份快照，期望版本 %s: %w", expected.SourceCommit, err)
		}
		return fail(err)
	}
	if !unmarked && snapshot.Metadata() != expected {
		return fail(fmt.Errorf("活动快照与期望版本 %s 不符", expected.SourceCommit))
	}
	if unmarked && migrate && !s.HasNodeTransition() {
		b, err = EncodeProvinceExpectation(snapshot)
		if err == nil {
			err = fsx.WriteFileAtomic(path, b, 0600)
		}
		if err != nil {
			return fail(fmt.Errorf("记录活动省份版本: %w", err))
		}
	}
	return snapshot, nil
}
