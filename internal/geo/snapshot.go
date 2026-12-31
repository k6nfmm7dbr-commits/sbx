package geo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
)

const (
	artifactMagic    = "SBX-PROVINCE-IPV4-v1\n"
	maxArtifactBytes = 8 * 1024 * 1024
	maxSnapshotCIDRs = 200_000
)

// ProvinceSnapshot is an immutable, validated IPv4 province data provider.
// Its zero value is invalid. Returned metadata and CIDRs do not alias it.
type ProvinceSnapshot struct {
	metadata DataMetadata
	ranges   map[string][]ipRange
}

func (s *ProvinceSnapshot) valid() bool { return s != nil && s.metadata.Verified }

// Metadata returns a value copy of source provenance and normalized data identity.
func (s *ProvinceSnapshot) Metadata() DataMetadata {
	if s == nil {
		return DataMetadata{}
	}
	return s.metadata
}

func snapshotFromCIDRs(m DataMetadata, text map[string]string) (*ProvinceSnapshot, error) {
	if m.IPv6Supported || m.CIDRCount > maxSnapshotCIDRs || m.CIDRCount < len(provinceOrder) {
		return nil, fmt.Errorf("invalid province IPv4 CIDR count or address family")
	}
	if err := validateMetadata(m, provinceOrder, text); err != nil {
		return nil, err
	}
	all := make([]ipRange, 0, m.CIDRCount)
	byProvince := make(map[string][]ipRange, len(provinceOrder))
	for _, name := range provinceOrder {
		var rs []ipRange
		for _, cidr := range strings.Split(text[name], ",") {
			p, err := netip.ParsePrefix(cidr)
			if err != nil || !p.Addr().Is4() || p != p.Masked() || p.String() != cidr {
				return nil, fmt.Errorf("invalid IPv4 CIDR in province %s", name)
			}
			a := p.Addr().As4()
			start := be32(a[:])
			r := ipRange{start, start | (^uint32(0) >> uint(p.Bits()))}
			if len(rs) > 0 && start <= rs[len(rs)-1].end {
				return nil, fmt.Errorf("unordered or overlapping CIDRs in province %s", name)
			}
			rs = appendMerged(rs, r)
		}
		var cidrs []string
		for _, r := range rs {
			cidrs = appendRangeCIDRs(cidrs, r.start, r.end)
		}
		if strings.Join(cidrs, ",") != text[name] {
			return nil, fmt.Errorf("noncanonical CIDRs in province %s", name)
		}
		all = append(all, rs...)
		byProvince[name] = rs
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	for i := 1; i < len(all); i++ {
		if all[i].start <= all[i-1].end {
			return nil, fmt.Errorf("overlapping coverage across provinces")
		}
	}
	m.Verified = true
	return &ProvinceSnapshot{metadata: m, ranges: byProvince}, nil
}

func renderCIDRs(ranges map[string][]ipRange) (map[string]string, int, string, error) {
	text := make(map[string]string, len(provinceOrder))
	h := sha256.New()
	count := 0
	for _, name := range provinceOrder {
		var cidrs []string
		for _, r := range ranges[name] {
			cidrs = appendRangeCIDRs(cidrs, r.start, r.end)
			if count+len(cidrs) > maxSnapshotCIDRs {
				return nil, 0, "", fmt.Errorf("province snapshot exceeds IPv4 CIDR limit")
			}
		}
		if len(cidrs) == 0 {
			return nil, 0, "", fmt.Errorf("province %s has no IPv4 coverage", name)
		}
		count += len(cidrs)
		text[name] = strings.Join(cidrs, ",")
		fmt.Fprintf(h, "%s%c%s\n", name, byte(0), text[name])
	}
	return text, count, hex.EncodeToString(h.Sum(nil)), nil
}

// WriteTo emits the compact v1 artifact. It is not the raw upstream source.
// The writer must stage and atomically publish it in a trusted directory.
func (s *ProvinceSnapshot) WriteTo(w io.Writer) (int64, error) {
	if !s.valid() {
		return 0, fmt.Errorf("province snapshot is not validated")
	}
	m := s.metadata
	if err := validateSourceProvenance(m); err != nil {
		return 0, err
	}
	m.Verified = false // computed at read time, not trusted from the artifact
	text, _, _, err := renderCIDRs(s.ranges)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(snapshotArtifact{Metadata: m, CIDRs: text})
	if err != nil {
		return 0, err
	}
	hdr := fmt.Sprintf("%s%x\n", artifactMagic, sha256.Sum256(body))
	if len(hdr)+len(body) > maxArtifactBytes {
		return 0, fmt.Errorf("province snapshot exceeds artifact size limit")
	}
	return io.Copy(w, io.MultiReader(strings.NewReader(hdr), bytes.NewReader(body)))
}

type snapshotArtifact struct {
	Metadata DataMetadata      `json:"source"`
	CIDRs    map[string]string `json:"cidrs"`
}

func decodeProvinceSnapshot(r io.Reader) (*ProvinceSnapshot, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxArtifactBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxArtifactBytes {
		return nil, fmt.Errorf("province snapshot exceeds artifact size limit")
	}
	data, ok := bytes.CutPrefix(data, []byte(artifactMagic))
	if !ok {
		return nil, fmt.Errorf("unknown province snapshot format")
	}
	checksum, body, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || string(checksum) != fmt.Sprintf("%x", sha256.Sum256(body)) {
		return nil, fmt.Errorf("province snapshot artifact checksum mismatch")
	}
	var d snapshotArtifact
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("decode province snapshot: %w", err)
	}
	// Require the unique output encoding (no duplicate/unknown fields, whitespace
	// variants, or trailing input); the digest is an integrity check, not a signature.
	canonical, err := json.Marshal(d)
	if err != nil || !bytes.Equal(canonical, body) || d.Metadata.Verified {
		return nil, fmt.Errorf("noncanonical province snapshot artifact")
	}
	if err := validateSourceProvenance(d.Metadata); err != nil {
		return nil, err
	}
	return snapshotFromCIDRs(d.Metadata, d.CIDRs)
}

// LoadProvinceSnapshot validates a local snapshot without consulting the network.
// Only an absent file returns os.IsNotExist; invalid existing artifacts must not
// fall back to the embedded baseline. The caller must protect the parent directory.
func LoadProvinceSnapshot(path string) (*ProvinceSnapshot, error) {
	var loader ProvinceSnapshotLoader
	return loader.Load(path)
}

// ProvinceSnapshotLoader caches unchanged validated files. A zero value is ready
// to use. The same loader can be used concurrently; it must not be copied after use.
type ProvinceSnapshotLoader struct {
	mu       sync.Mutex
	stat     syscall.Stat_t
	snapshot *ProvinceSnapshot
}

// Load opens the path on every call and compares inode identity and change time
// before returning cached data, so atomic replacements and in-place writes both
// force validation. Failed reads never return previously cached data.
func (l *ProvinceSnapshotLoader) Load(path string) (*ProvinceSnapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		l.snapshot = nil
		return nil, err
	}
	defer f.Close()
	stat, err := provinceFileStat(f)
	if err != nil {
		l.snapshot = nil
		return nil, err
	}
	if l.snapshot != nil && sameProvinceFile(stat, l.stat) {
		return l.snapshot, nil
	}
	l.snapshot = nil
	s, err := decodeProvinceSnapshot(f)
	if err != nil {
		return nil, err
	}
	after, err := provinceFileStat(f)
	if err != nil {
		return nil, err
	}
	if !sameProvinceFile(stat, after) {
		return nil, fmt.Errorf("province snapshot changed while reading")
	}
	l.stat, l.snapshot = after, s
	return s, nil
}

func provinceFileStat(f *os.File) (syscall.Stat_t, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return st, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0022 != 0 || st.Uid != uint32(os.Geteuid()) {
		return st, fmt.Errorf("province snapshot must be a regular file owned by the effective user and not writable by group or others")
	}
	if st.Size <= 0 || st.Size > maxArtifactBytes {
		return st, fmt.Errorf("province snapshot file has invalid size")
	}
	return st, nil
}

func sameProvinceFile(a, b syscall.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Size == b.Size && a.Mode == b.Mode &&
		a.Uid == b.Uid && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

// The embedded geo dataset only covers IPv4. Unknown addresses stay blank.
type namedRange struct {
	ipRange
	name string
}

// Reuse the validated, merged ranges instead of re-parsing every CIDR.
var onlineRanges = sync.OnceValue(func() []namedRange {
	snapshot, err := EmbeddedProvinceSnapshot()
	if err != nil {
		return nil
	}
	var all []namedRange
	for name, rs := range snapshot.ranges {
		for _, r := range rs {
			all = append(all, namedRange{r, name})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	return all
})

func LookupProvince(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Unmap().Is4() {
		return ""
	}
	a := ip.Unmap().As4()
	k := be32(a[:])
	rs := onlineRanges()
	i := sort.Search(len(rs), func(i int) bool { return rs[i].end >= k })
	if i < len(rs) && rs[i].start <= k {
		return rs[i].name
	}
	return ""
}
