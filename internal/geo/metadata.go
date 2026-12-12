package geo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// DataMetadata describes an immutable ip2region source and its derived CIDRs.
// Verified means the snapshot passed validation; GeoIP is not an authoritative
// statement of physical location.
type DataMetadata struct {
	SourceCommit           string `json:"source_commit"`
	SourceSHA256           string `json:"source_sha256"`
	SourceURL              string `json:"source_url"`
	SourceGitBlob          string `json:"source_git_blob,omitempty"`
	SourceBytes            int64  `json:"source_bytes"`
	SourceRecords          int    `json:"source_records"`
	ChinaRecords           int    `json:"china_records"`
	UnknownProvinceRecords int    `json:"unknown_province_records"`
	CIDRCount              int    `json:"cidr_count"`
	DataSHA256             string `json:"data_sha256"`
	GeneratorVersion       string `json:"generator_version"`
	SourceFirstIP          string `json:"source_first_ip"`
	SourceLastIP           string `json:"source_last_ip"`
	Verified               bool   `json:"verified"`
	IPv6Supported          bool   `json:"ipv6_supported"`
}

// Metadata returns a value copy; no runtime lookup or download is performed.
func Metadata() DataMetadata {
	s, err := EmbeddedProvinceSnapshot()
	if err != nil {
		return provinceMetadata
	}
	return s.Metadata()
}

// Validate rejects incomplete/unverified embedded data before new restrictions
// are enabled. CIDRs also validates on first use.
func Validate() error {
	_, err := EmbeddedProvinceSnapshot()
	return err
}

func validateMetadata(m DataMetadata, order []string, data map[string]string) error {
	isHex := func(s string, length int) bool {
		b, err := hex.DecodeString(s)
		return err == nil && len(b)*2 == length && len(s) == length
	}
	if !isHex(m.SourceCommit, 40) || !isHex(m.SourceSHA256, 64) ||
		!isHex(m.DataSHA256, 64) || m.SourceBytes <= 0 || m.SourceRecords <= 0 ||
		m.ChinaRecords <= 0 || m.UnknownProvinceRecords < 0 ||
		m.UnknownProvinceRecords >= m.ChinaRecords || m.ChinaRecords > m.SourceRecords ||
		m.SourceFirstIP != "0.0.0.0" || m.SourceLastIP != "255.255.255.255" ||
		m.GeneratorVersion != "province-cidr-v2" || len(order) != 34 || len(data) != len(order) {
		return fmt.Errorf("省份数据来源或完整性元数据无效")
	}
	h := sha256.New()
	count := 0
	seen := map[string]bool{}
	for _, name := range order {
		text, ok := data[name]
		if !ok || name == "" || seen[name] || text == "" {
			return fmt.Errorf("省份数据缺失或重复: %s", name)
		}
		seen[name] = true
		fmt.Fprintf(h, "%s%c%s\n", name, byte(0), text)
		count++
		for _, c := range text {
			if c == ',' {
				count++
			}
		}
	}
	if count != m.CIDRCount || hex.EncodeToString(h.Sum(nil)) != m.DataSHA256 {
		return fmt.Errorf("省份数据数量或 SHA256 校验失败")
	}
	return nil
}
