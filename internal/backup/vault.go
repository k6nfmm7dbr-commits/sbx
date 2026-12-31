package backup

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"
	"time"
)

var idPattern = regexp.MustCompile(`^[mair][0-9a-f]{64}$`)

type Vault struct{ dir string }
type Item struct {
	ID         string
	Size, Time int64
}
type Schedule struct {
	Hours, Keep int
	Next        int64
	Failed      bool
}

func Open() (Vault, error) {
	v := Vault{filepath.Join(config.AppDir(), "history")}
	if !filepath.IsAbs(v.dir) {
		return v, Invalid
	}
	if e := os.Mkdir(v.dir, 0700); e != nil && !os.IsExist(e) {
		return v, e
	}
	st, e := os.Lstat(v.dir)
	if e != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return v, Invalid
	}
	return v, nil
}
func regular(path string) bool          { st, e := os.Lstat(path); return e == nil && st.Mode().IsRegular() }
func (v Vault) path(name string) string { return filepath.Join(v.dir, name) }
func (v Vault) List() ([]Item, error) {
	items := []Item{}
	ds, e := os.ReadDir(v.dir)
	if e != nil {
		return nil, e
	}
	for _, d := range ds {
		if !idPattern.MatchString(d.Name()) {
			continue
		}
		s, e := d.Info()
		if e != nil {
			return nil, e
		}
		if !s.Mode().IsRegular() {
			return nil, Invalid
		}
		items = append(items, Item{d.Name(), s.Size(), s.ModTime().UnixMilli()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Time > items[j].Time })
	return items, nil
}
func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func (v Vault) read(id string) ([]byte, error) {
	if !idPattern.MatchString(id) || !regular(v.path(id)) {
		return nil, Invalid
	}
	f, e := os.Open(v.path(id))
	if e != nil {
		return nil, e
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, Limit+1))
	if e != nil || len(data) > Limit || digest(data) != id[1:] {
		return nil, Invalid
	}
	return data, nil
}
func Allows(id, scope string) bool {
	return idPattern.MatchString(id) && (scope == "db" || id[0] != 'i' && (scope == "config" || scope == "forward"))
}
func history(kind byte, b []byte) ([]byte, error) {
	if kind == 'i' {
		return b, nil
	}
	_, h, e := split(b)
	return h, e
}
func (v Vault) Verify(id string) error {
	data, e := v.read(id)
	if e != nil {
		return e
	}
	data, e = history(id[0], data)
	if e != nil {
		return e
	}
	_, e = walk(data, nil)
	return e
}
func (v Vault) Export(id, password string) ([]byte, error) {
	data, e := v.read(id)
	if e != nil {
		return nil, e
	}
	data, e = history(id[0], data)
	if e != nil {
		return nil, e
	}
	return crypt(data, password, true)
}
func (v Vault) Import(data []byte, password string) (string, error) {
	plain, e := crypt(data, password, false)
	if e != nil {
		return "", e
	}
	return v.save("i", plain)
}
func space(dir string, need int64) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(dir, &st) == nil && int64(st.Bavail)*int64(st.Bsize) > need+Limit
}
func (v Vault) save(kind string, data []byte) (string, error) {
	if len(data) > Limit || !space(v.dir, int64(len(data))) {
		return "", Full
	}
	h, e := history(kind[0], data)
	if e != nil {
		return "", e
	}
	if _, e := walk(h, nil); e != nil {
		return "", e
	}
	id := kind + digest(data)
	if !idPattern.MatchString(id) {
		return "", Invalid
	}
	items, e := v.List()
	if e != nil {
		return "", e
	}
	n := 0
	for _, x := range items {
		if x.ID == id {
			return "", Invalid
		}
		if x.ID[0] == kind[0] {
			n++
		}
	}
	if n >= 10 && kind != "a" && kind != "r" {
		return "", Full
	}
	return id, fsx.WriteFileAtomic(v.path(id), data, 0600)
}
func (v Vault) Create(kind string) (string, error) {
	if kind != "m" && kind != "a" && kind != "r" {
		return "", Invalid
	}
	c, e := config.LoadStrict()
	if e != nil {
		return "", e
	}
	data, e := snapshot(v.dir, c)
	if e != nil {
		return "", e
	}
	return v.save(kind, data)
}
func (v Vault) Delete(id string) error {
	if !idPattern.MatchString(id) || id[0] == 'r' || !regular(v.path(id)) {
		return Invalid
	}
	return fsx.RemoveDurable(v.path(id))
}
func (s Schedule) valid() bool {
	return (s.Hours == 0 || s.Hours == 6 || s.Hours == 24 || s.Hours == 168) && s.Keep >= 1 && s.Keep <= 10
}
func (v Vault) Plan() (Schedule, error) {
	p := v.path("schedule.json")
	var s Schedule
	if _, e := os.Lstat(p); os.IsNotExist(e) {
		return Schedule{Keep: 5}, nil
	}
	if !regular(p) {
		return s, Invalid
	}
	b, e := os.ReadFile(p)
	if e != nil || json.Unmarshal(b, &s) != nil || !s.valid() {
		return s, Invalid
	}
	return s, nil
}
func (v Vault) store(s Schedule) error {
	if !s.valid() {
		return Invalid
	}
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	return fsx.WriteFileAtomic(v.path("schedule.json"), b, 0600)
}
func (v Vault) Set(hours, keep int) error {
	s := Schedule{Hours: hours, Keep: keep}
	if hours != 0 {
		s.Next = time.Now().Unix() + int64(hours)*3600
	}
	return v.store(s)
}
func (v Vault) Tick(now int64) error {
	s, e := v.Plan()
	if e != nil || s.Hours == 0 || now < s.Next {
		return e
	}
	id, e := v.Create("a")
	if e == nil {
		var items []Item
		items, e = v.List()
		n := 1
		for _, x := range items {
			if x.ID[0] != 'a' || x.ID == id {
				continue
			}
			n++
			if n > s.Keep {
				if e = v.Delete(x.ID); e != nil {
					break
				}
			}
		}
	}
	s.Failed = e != nil
	s.Next = now + int64(s.Hours)*3600
	if e != nil {
		s.Next = now + 3600
	}
	if err := v.store(s); err != nil {
		return err
	}
	return e
}
