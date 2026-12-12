package geo

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" // Git object identity, as published by GitHub; not a signature.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
	"unicode/utf8"
)

const (
	upstreamRepo         = "lionsoul2014/ip2region"
	upstreamPath         = "data/ipv4_source.txt"
	upstreamAPI          = "https://api.github.com/repos/" + upstreamRepo
	latestProvinceCommit = upstreamAPI + "/commits?path=" + upstreamPath + "&per_page=1"
	maxSourceBytes       = 64 * 1024 * 1024
	maxSourceRecords     = 1_000_000
	maxSourceLine        = 4096
	maxGitHubJSON        = 256 * 1024
	maxIPv4              = 1<<32 - 1
)

func rawProvinceURL(commit string) string {
	return "https://raw.githubusercontent.com/" + upstreamRepo + "/" + commit + "/" + upstreamPath
}

func lowerHex(s string, size int) bool {
	if len(s) != size {
		return false
	}
	for i := range len(s) {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validateSourceProvenance(m DataMetadata) error {
	if !lowerHex(m.SourceCommit, 40) || !lowerHex(m.SourceSHA256, 64) || !lowerHex(m.SourceGitBlob, 40) ||
		m.SourceURL != rawProvinceURL(m.SourceCommit) || m.SourceBytes <= 0 || m.SourceBytes > maxSourceBytes ||
		m.SourceRecords <= 0 || m.SourceRecords > maxSourceRecords || m.ChinaRecords-m.UnknownProvinceRecords < len(provinceOrder) {
		return fmt.Errorf("invalid province snapshot source provenance")
	}
	if m.SourceCommit == provinceMetadata.SourceCommit {
		m.Verified = false
		if m != provinceMetadata {
			return fmt.Errorf("province source does not match the known embedded revision")
		}
	}
	return nil
}

// FetchProvinceCandidate resolves the latest upstream change to the IPv4 source,
// pins its commit, Git blob and size, and validates the entire IPv4 partition.
// It writes no state. The HTTPS connection to the fixed GitHub repository is the
// provenance trust anchor; there are no caller-provided URLs or credentials.
func FetchProvinceCandidate(ctx context.Context) (*ProvinceSnapshot, error) {
	transport := &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 8 * time.Second}).DialContext,
		TLSHandshakeTimeout:    8 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 32 * 1024,
		IdleConnTimeout:        10 * time.Second,
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return fetchProvinceCandidate(ctx, client)
}

// A private client seam supports deterministic tests without widening the public
// API's network trust boundary.
func fetchProvinceCandidate(ctx context.Context, client *http.Client) (*ProvinceSnapshot, error) {
	var commits []struct {
		SHA string `json:"sha"`
	}
	if err := getGitHubJSON(ctx, client, latestProvinceCommit, &commits); err != nil {
		return nil, fmt.Errorf("resolve latest province source commit: %w", err)
	}
	if len(commits) != 1 || !lowerHex(commits[0].SHA, 40) {
		return nil, fmt.Errorf("invalid latest province source commit response")
	}
	commit := commits[0].SHA
	var blob struct {
		SHA  string `json:"sha"`
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if err := getGitHubJSON(ctx, client, upstreamAPI+"/contents/"+upstreamPath+"?ref="+commit, &blob); err != nil {
		return nil, fmt.Errorf("resolve pinned province source blob: %w", err)
	}
	if blob.Type != "file" || blob.Path != upstreamPath || !lowerHex(blob.SHA, 40) || blob.Size <= 0 || blob.Size > maxSourceBytes {
		return nil, fmt.Errorf("invalid pinned province source blob metadata")
	}
	url := rawProvinceURL(commit)
	resp, err := openProvinceURL(ctx, client, url, "text/plain")
	if err != nil {
		return nil, fmt.Errorf("download pinned province source: %w", err)
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && resp.ContentLength != blob.Size {
		return nil, fmt.Errorf("province source HTTP length differs from pinned blob size")
	}
	return parseProvinceSource(resp.Body, DataMetadata{
		SourceCommit: commit, SourceGitBlob: blob.SHA, SourceURL: url, SourceBytes: blob.Size,
	})
}

func openProvinceURL(ctx context.Context, client *http.Client, url, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "sbx-province-ipv4")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected upstream content encoding")
	}
	return resp, nil
}

func getGitHubJSON(ctx context.Context, client *http.Client, url string, v any) error {
	resp, err := openProvinceURL(ctx, client, url, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubJSON+1))
	if err != nil {
		return err
	}
	if len(data) > maxGitHubJSON {
		return fmt.Errorf("upstream metadata exceeds size limit")
	}
	return json.Unmarshal(data, v)
}

func parseProvinceSource(r io.Reader, m DataMetadata) (*ProvinceSnapshot, error) {
	if m.SourceBytes <= 0 || m.SourceBytes > maxSourceBytes {
		return nil, fmt.Errorf("invalid pinned province source size")
	}
	limited := &io.LimitedReader{R: r, N: m.SourceBytes + 1}
	blob, digest := sha1.New(), sha256.New()
	fmt.Fprintf(blob, "blob %d\x00", m.SourceBytes)
	scanner := bufio.NewScanner(io.TeeReader(limited, io.MultiWriter(blob, digest)))
	scanner.Buffer(make([]byte, maxSourceLine), maxSourceLine)
	rs := make(map[string][]ipRange, len(provinceOrder))
	var next uint64
	for scanner.Scan() {
		m.SourceRecords++
		if m.SourceRecords > maxSourceRecords {
			return nil, fmt.Errorf("province source exceeds record limit")
		}
		line := scanner.Bytes()
		if !utf8.Valid(line) || bytes.IndexByte(line, 0) >= 0 {
			return nil, fmt.Errorf("province source line %d: invalid text", m.SourceRecords)
		}
		var fields [7][]byte
		for i := 0; i < len(fields)-1; i++ {
			var ok bool
			fields[i], line, ok = bytes.Cut(line, []byte{'|'})
			if !ok || len(fields[i]) == 0 {
				return nil, fmt.Errorf("province source line %d: expected seven nonempty fields", m.SourceRecords)
			}
		}
		if len(line) == 0 || bytes.IndexByte(line, '|') >= 0 {
			return nil, fmt.Errorf("province source line %d: expected seven nonempty fields", m.SourceRecords)
		}
		start, sOK := parseSourceAddr(fields[0])
		end, eOK := parseSourceAddr(fields[1])
		if !sOK || !eOK || uint64(start) != next || end < start {
			return nil, fmt.Errorf("province source line %d: noncanonical, gapped, overlapping, or reversed IPv4 range", m.SourceRecords)
		}
		next = uint64(end) + 1
		if string(fields[2]) != "中国" {
			continue
		}
		m.ChinaRecords++
		if string(fields[3]) == "0" {
			m.UnknownProvinceRecords++
			continue // Unknown province is intentionally outside all allow sets.
		}
		province, ok := alias[string(fields[3])]
		if !ok {
			return nil, fmt.Errorf("province source line %d: unrecognized Chinese province", m.SourceRecords)
		}
		rs[province] = appendMerged(rs[province], ipRange{start, end})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read province source: %w", err)
	}
	if limited.N != 1 || hex.EncodeToString(blob.Sum(nil)) != m.SourceGitBlob {
		return nil, fmt.Errorf("province source differs from pinned Git blob or size")
	}
	if next != 1<<32 {
		return nil, fmt.Errorf("province source does not cover the entire IPv4 space")
	}
	m.SourceSHA256 = hex.EncodeToString(digest.Sum(nil))
	m.SourceFirstIP = "0.0.0.0"
	m.SourceLastIP = "255.255.255.255"
	// Same canonical digest algorithm as the offline generator.
	m.GeneratorVersion = "province-cidr-v2"
	text, count, hash, err := renderCIDRs(rs)
	if err != nil {
		return nil, err
	}
	m.CIDRCount, m.DataSHA256 = count, hash
	if err := validateSourceProvenance(m); err != nil {
		return nil, err
	}
	return snapshotFromCIDRs(m, text)
}

func parseSourceAddr(text []byte) (uint32, bool) {
	a, err := netip.ParseAddr(string(text))
	if err != nil || !a.Is4() {
		return 0, false
	}
	v := a.As4()
	return be32(v[:]), true
}
