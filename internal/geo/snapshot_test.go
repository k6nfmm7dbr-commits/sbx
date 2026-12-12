package geo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fixtureCommit = "2345678901234567890123456789012345678901"

func provinceSourceFixture() string {
	var b strings.Builder
	b.WriteString("0.0.0.0|0.0.0.0|Reserved|Reserved|0|0|0\n")
	for i, name := range Names() {
		fmt.Fprintf(&b, "0.0.0.%d|0.0.0.%d|中国|%s|0|0|CN\n", i+1, i+1, name)
	}
	b.WriteString("0.0.0.35|0.0.0.35|中国|0|0|0|CN\n")
	b.WriteString("0.0.0.36|255.255.255.255|Reserved|Reserved|0|0|0\n")
	return b.String()
}

func pinFixture(body string) DataMetadata {
	return DataMetadata{SourceCommit: fixtureCommit, SourceURL: rawProvinceURL(fixtureCommit),
		SourceGitBlob: fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(body), body)))), SourceBytes: int64(len(body))}
}

func TestProvinceSourceValidation(t *testing.T) {
	body := provinceSourceFixture()
	parse := func(s string) (*ProvinceSnapshot, error) {
		return parseProvinceSource(strings.NewReader(s), pinFixture(s))
	}
	s, err := parse(body)
	if err != nil {
		t.Fatal(err)
	}
	m := s.Metadata()
	if !m.Verified || m.ChinaRecords != 35 || m.UnknownProvinceRecords != 1 || m.CIDRCount != 34 || m.SourceRecords != 37 {
		t.Fatalf("unexpected metadata: %+v", m)
	}
	cidrs, err := s.CIDRs(Names())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cidrs {
		if c == "0.0.0.0/32" || c == "0.0.0.35/32" {
			t.Fatalf("reserved or unknown range got in allow set: %s", c)
		}
	}
	for name, src := range map[string]string{
		"gap":                      strings.Replace(body, "0.0.0.36|", "0.0.0.37|", 1),
		"overlap":                  strings.Replace(body, "0.0.0.36|", "0.0.0.35|", 1),
		"truncated IPv4 space":     strings.Replace(body, "255.255.255.255|", "255.255.255.254|", 1),
		"unknown Chinese province": strings.Replace(body, "中国|北京|", "中国|新名称|", 1),
		"missing province":         strings.Replace(body, "中国|北京|", "中国|0|", 1),
		"noncanonical":             strings.Replace(body, "0.0.0.36|", "0.0.0.036|", 1),
		"IPv6":                     strings.Replace(body, "0.0.0.36|", "::ffff:0.0.0.36|", 1),
		"empty field":              strings.Replace(body, "Reserved|Reserved|", "Reserved||", 1),
		"overlong line":            strings.Replace(body, "Reserved|", strings.Repeat("x", maxSourceLine)+"|", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse(src); err == nil {
				t.Fatal("accepted malformed source with a matching Git blob")
			}
		})
	}
	if _, err := parseProvinceSource(strings.NewReader(strings.Replace(body, "|0|0|0", "|0|0|Z", 1)), pinFixture(body)); err == nil {
		t.Fatal("accepted valid-looking body with incorrect Git blob")
	}
	if _, err := parseProvinceSource(strings.NewReader(body+"\n"), pinFixture(body)); err == nil {
		t.Fatal("accepted source exceeding pinned size")
	}
}

type provinceTestTransport func(*http.Request) (*http.Response, error)

func (f provinceTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProvinceFetchPinsCommitThenBlob(t *testing.T) {
	body := provinceSourceFixture()
	pin := pinFixture(body)
	urls := []string{latestProvinceCommit, upstreamAPI + "/contents/" + upstreamPath + "?ref=" + pin.SourceCommit, pin.SourceURL}
	data := []string{fmt.Sprintf(`[{"sha":%q}]`, pin.SourceCommit),
		fmt.Sprintf(`{"type":"file","path":%q,"sha":%q,"size":%d,"download_url":"https://example.invalid/ignored"}`, upstreamPath, pin.SourceGitBlob, pin.SourceBytes), body}
	i := 0
	c := &http.Client{Transport: provinceTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Helper()
		if i >= len(urls) || r.URL.String() != urls[i] || r.Method != http.MethodGet || r.Header.Get("Accept-Encoding") != "identity" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		out := data[i]
		i++
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(out)), ContentLength: int64(len(out))}, nil
	})}
	s, err := fetchProvinceCandidate(context.Background(), c)
	if err != nil || i != 3 || s.Metadata().SourceGitBlob != pin.SourceGitBlob {
		t.Fatalf("candidate=%v requests=%d err=%v", s != nil, i, err)
	}
}

func TestProvinceArtifactAndCache(t *testing.T) {
	body := provinceSourceFixture()
	s, err := parseProvinceSource(strings.NewReader(body), pinFixture(body))
	if err != nil {
		t.Fatal(err)
	}
	var enc bytes.Buffer
	if n, err := s.WriteTo(&enc); err != nil || n != int64(enc.Len()) {
		t.Fatalf("write: %d %v", n, err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "province.snapshot")
	var loader ProvinceSnapshotLoader
	if _, err := loader.Load(p); !os.IsNotExist(err) {
		t.Fatalf("missing: %v", err)
	}
	if err := os.WriteFile(p, enc.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := loader.Load(p)
	if err != nil || before.Metadata() != s.Metadata() {
		t.Fatalf("roundtrip: %v", err)
	}
	cached, err := loader.Load(p)
	if err != nil || cached != before {
		t.Fatalf("cache miss: %v", err)
	}
	dirty := bytes.Clone(enc.Bytes())
	dirty[len(dirty)-2] ^= 1
	next := filepath.Join(dir, "replacement")
	if err := os.WriteFile(next, dirty, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, p); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.Load(p); err == nil || os.IsNotExist(err) {
		t.Fatalf("corrupt replacement: %v", err)
	}
	if err := os.WriteFile(p, enc.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.Load(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.Load(p); err == nil {
		t.Fatal("accepted public write access")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.Load(link); err == nil || os.IsNotExist(err) {
		t.Fatalf("dangling symlink must not enable embedded fallback: %v", err)
	}
	if _, err := loader.Load(dir); err == nil {
		t.Fatal("accepted directory")
	}
}

func TestProvinceDiffTransferAndIPv4Boundaries(t *testing.T) {
	body := provinceSourceFixture()
	a, err := parseProvinceSource(strings.NewReader(body), pinFixture(body))
	if err != nil {
		t.Fatal(err)
	}
	body = strings.NewReplacer("中国|北京|", "中国|天津|", "中国|天津|", "中国|北京|").Replace(body)
	b, err := parseProvinceSource(strings.NewReader(body), pinFixture(body))
	if err != nil {
		t.Fatal(err)
	}
	diffs, err := DiffProvinceSnapshots(a, b)
	want := CoverageDiff{Added: []IPv4Range{{u32addr(2), u32addr(2)}}, Removed: []IPv4Range{{u32addr(1), u32addr(1)}}, AddedAddresses: 1, RemovedAddresses: 1}
	if err != nil || len(diffs) != 34 || diffs[0].Province != "北京" || !reflect.DeepEqual(diffs[0].CoverageDiff, want) {
		t.Fatalf("diff: %v %v", diffs, err)
	}
	if d, err := DiffProvinceCoverage(a, b, []string{"北京市", "天津", "北京"}); err != nil || d.AddedAddresses != 0 || d.RemovedAddresses != 0 {
		t.Fatalf("internal transfer changed union: %v %v", d, err)
	}
	if d := diffRanges(nil, []ipRange{{0, maxIPv4}}); d.AddedAddresses != 1<<32 {
		t.Fatalf("full IPv4 count overflows: %v", d)
	}
	edges := diffRanges([]ipRange{{1, maxIPv4 - 1}}, []ipRange{{0, maxIPv4}})
	if !reflect.DeepEqual(edges.Added, []IPv4Range{{u32addr(0), u32addr(0)}, {u32addr(maxIPv4), u32addr(maxIPv4)}}) || edges.AddedAddresses != 2 {
		t.Fatalf("wrong IPv4 edge difference: %v", edges)
	}
}

// Set SBX_TEST_IP2REGION_SOURCE to the original upstream file to check generator
// parity without putting a 37 MB fixture in the repository.
func TestProvinceFullSourceParity(t *testing.T) {
	path := os.Getenv("SBX_TEST_IP2REGION_SOURCE")
	if path == "" {
		t.Skip("set SBX_TEST_IP2REGION_SOURCE to run full source parity")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pin := DataMetadata{SourceCommit: provinceMetadata.SourceCommit, SourceURL: provinceMetadata.SourceURL,
		SourceGitBlob: provinceMetadata.SourceGitBlob, SourceBytes: provinceMetadata.SourceBytes}
	candidate, err := parseProvinceSource(f, pin)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := EmbeddedProvinceSnapshot()
	if err != nil || candidate.Metadata() != baseline.Metadata() {
		t.Fatalf("embedded provenance mismatch: %+v; %v", candidate.Metadata(), err)
	}
	diffs, err := DiffProvinceSnapshots(baseline, candidate)
	if err != nil || len(diffs) != len(Names()) {
		t.Fatalf("embedded diff: %v", err)
	}
	for _, d := range diffs {
		if d.AddedAddresses != 0 || d.RemovedAddresses != 0 {
			t.Fatalf("runtime parser diverged from embedded snapshot: %s", d.Province)
		}
	}
}

// Live mode verifies the production transport and trust boundary independently
// of the deterministic tests. It performs public read-only HTTP requests.
func TestProvinceFetchLive(t *testing.T) {
	if os.Getenv("SBX_TEST_IP2REGION_LIVE") != "1" {
		t.Skip("set SBX_TEST_IP2REGION_LIVE=1 to test the real upstream")
	}
	s, err := FetchProvinceCandidate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var artifact bytes.Buffer
	if _, err := s.WriteTo(&artifact); err != nil {
		t.Fatal(err)
	}
	t.Logf("commit=%s blob=%s records=%d artifact=%d", s.Metadata().SourceCommit, s.Metadata().SourceGitBlob, s.Metadata().SourceRecords, artifact.Len())
}
