package nodes

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
)

// SanitizeRouteFinal normalizes the candidate only, before sing-box check.
func SanitizeRouteFinal(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	v, err := DecodeJSON(data)
	if err != nil {
		return err
	}
	cfg, ok := v.(map[string]any)
	if !ok {
		return errors.New("sing-box config must be an object")
	}
	if route, ok := cfg["route"].(map[string]any); ok {
		normalizeRouteFinal(cfg, route)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return err
	}
	return fsx.WriteFileAtomic(path, buf.Bytes(), 0o600)
}

// Resolve the default before constructing any dependent route or DNS rules.
// A rebuild historically supplied "direct" if final was missing; keep that
// preference, then the old candidate repair (first direct). With neither,
// use sing-box's first outbound so managed rules target the actual fallback.
func normalizeRouteFinal(cfg, route map[string]any) {
	raw, _ := cfg["outbounds"].([]any)
	value, hasFinal := route["final"]
	final, _ := value.(string)
	if value != nil {
		if _, ok := value.(string); !ok {
			return // let sing-box reject an invalid field type
		}
	}
	if !hasFinal {
		final = "direct"
	}
	var first, direct string
	for i, item := range raw {
		ob, _ := item.(map[string]any)
		if ob == nil || strings.HasPrefix(Str(ob, "tag"), nodeDNSPrefix) {
			continue
		}
		tag := outboundTag(ob, i)
		if final == tag {
			route["final"] = tag
			return
		}
		if first == "" {
			first = tag
		}
		if direct == "" && Str(ob, "type") == "direct" {
			direct = tag
		}
	}
	switch {
	case final != "" && direct != "":
		route["final"] = direct
	case first != "":
		route["final"] = first
	default:
		delete(route, "final") // implicit kernel fallback when there are no outbounds
	}
}

func outboundTag(outbound map[string]any, index int) string {
	if tag := Str(outbound, "tag"); tag != "" {
		return tag
	}
	return strconv.Itoa(index) // sing-box's implicit tag
}
