package nodes

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestAccessOfLegacyModesAndCorruption(t *testing.T) {
	cases := []struct {
		name     string
		node     Node
		mode     string
		selected []string
		issues   bool
	}{
		{"absent", Node{}, AccessModeAll, []string{}, false},
		{"empty array", Node{"allow": []any{}}, AccessModeAll, []string{}, false},
		{"null", Node{"allow": nil}, AccessModeAllowlist, []string{}, true},
		{"wrong type", Node{"allow": "Google"}, AccessModeAllowlist, []string{}, true},
		{"bad elements", Node{"allow": []any{42, nil, " "}}, AccessModeAllowlist, []string{}, true},
		{"known sorted", Node{"allow": []any{"TikTok", "Google", "TikTok"}}, AccessModeAllowlist, []string{"Google", "TikTok"}, false},
		{"removed preserved", Node{"allow": []any{"Bilibili", "Google"}}, AccessModeAllowlist, []string{"Bilibili", "Google"}, true},
		{"mapped preserved", Node{"allow": []any{"OpenAI"}}, AccessModeAllowlist, []string{"OpenAI"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := AccessOf(tc.node)
			if c.Services.Mode != tc.mode || !reflect.DeepEqual(c.Services.Selected, tc.selected) {
				t.Fatalf("services = %#v", c.Services)
			}
			if (len(c.Issues) > 0) != tc.issues {
				t.Fatalf("issues = %#v", c.Issues)
			}
			if !c.Services.DNS || !c.Services.Probes {
				t.Fatalf("legacy defaults: %#v", c.Services)
			}
			if HasAllow(tc.node) != (tc.mode == AccessModeAllowlist) {
				t.Fatalf("HasAllow disagrees: %#v", c)
			}
		})
	}
}

func TestAccessOfSourcesAndOptions(t *testing.T) {
	n := Node{"provinces": []any{"广东省", "广东", "不存在"}, "allow": []any{"Google"},
		"access_options": map[string]any{"dns": false, "probes": true}}
	c := AccessOf(n)
	if c.Sources.Mode != AccessModeAllowlist || !reflect.DeepEqual(c.Sources.Provinces, []string{"不存在", "广东"}) {
		t.Fatalf("sources = %#v", c.Sources)
	}
	if c.Services.DNS || !c.Services.Probes || len(c.Issues) == 0 {
		t.Fatalf("access = %#v", c)
	}
	for _, bad := range []any{nil, true, "bad", map[string]any{"dns": "yes"}} {
		got := AccessOf(Node{"allow": []any{"Google"}, "provinces": 42, "access_options": bad})
		if got.Sources.Mode != AccessModeAllowlist || got.Services.DNS || got.Services.Probes || len(got.Issues) == 0 {
			t.Errorf("bad options %#v: %#v", bad, got)
		}
	}
}

func TestNormalizeAccessAndLegacyWriteRoundTrip(t *testing.T) {
	input := AccessConfig{
		Services: ServiceAccess{Mode: AccessModeAllowlist, Selected: []string{"TikTok", " Google ", "Google"}, DNS: false, Probes: true},
		Sources:  SourceAccess{Mode: AccessModeAllowlist, Provinces: []string{"广东省", "上海市", "广东"}},
		Issues:   []string{"not client controlled"},
	}
	c, err := NormalizeAccess(input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Services.Selected, []string{"Google", "TikTok"}) ||
		!reflect.DeepEqual(c.Sources.Provinces, []string{"上海", "广东"}) || len(c.Issues) != 0 {
		t.Fatalf("normalized = %#v", c)
	}
	n := Node{"id": 1, "password": "unchanged"}
	SetAccess(n, c)
	if _, exists := n["access"]; exists {
		t.Fatal("不得存储第二份完整 access")
	}
	if n["password"] != "unchanged" {
		t.Fatal("其他字段被修改")
	}
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Node
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	got := AccessOf(decoded)
	if !reflect.DeepEqual(got, c) {
		t.Fatalf("round trip = %#v; want %#v", got, c)
	}
	all := AccessConfig{Services: ServiceAccess{Mode: AccessModeAll}, Sources: SourceAccess{Mode: AccessModeAll}}
	SetAccess(n, all)
	if _, ok := n["allow"]; ok {
		t.Fatal("all 应删除旧 allow")
	}
	if _, ok := n["provinces"]; ok {
		t.Fatal("all 应删除旧 provinces")
	}
	got = AccessOf(n)
	if got.Services.Mode != AccessModeAll || got.Services.DNS || got.Services.Probes {
		t.Fatalf("all = %#v", got)
	}
}

func TestNormalizeAccessRejectsInvalidAndSetAccessIsDefensive(t *testing.T) {
	good := AccessConfig{Services: ServiceAccess{Mode: AccessModeAll}, Sources: SourceAccess{Mode: AccessModeAll}}
	cases := []AccessConfig{
		{Services: ServiceAccess{Mode: AccessModeAll, Selected: []string{"Google"}}, Sources: good.Sources},
		{Services: ServiceAccess{Mode: AccessModeAllowlist}, Sources: good.Sources},
		{Services: ServiceAccess{Mode: AccessModeAllowlist, Selected: []string{"Google", " "}}, Sources: good.Sources},
		{Services: ServiceAccess{Mode: AccessModeAllowlist, Selected: []string{"Google", "Unknown"}}, Sources: good.Sources},
		{Services: ServiceAccess{Mode: "bad"}, Sources: good.Sources},
		{Services: good.Services, Sources: SourceAccess{Mode: AccessModeAll, Provinces: []string{"广东"}}},
		{Services: good.Services, Sources: SourceAccess{Mode: AccessModeAllowlist}},
		{Services: good.Services, Sources: SourceAccess{Mode: AccessModeAllowlist, Provinces: []string{"广东", "不存在"}}},
		{Services: good.Services, Sources: SourceAccess{Mode: "bad"}},
	}
	for i, c := range cases {
		if _, err := NormalizeAccess(c); err == nil {
			t.Errorf("case %d: expected error", i)
		}
		n := Node{"allow": []any{"Google"}}
		before, _ := json.Marshal(n)
		SetAccess(n, c)
		after, _ := json.Marshal(n)
		if string(before) != string(after) {
			t.Errorf("case %d mutated node", i)
		}
	}
}

func TestPublicNodesExposesRawInvalidServiceAndIssues(t *testing.T) {
	dto := PublicNodes([]Node{{"id": 1, "allow": []any{"Bilibili", "Google"}}})[0]
	if !reflect.DeepEqual(dto.Access.Services.Selected, []string{"Bilibili", "Google"}) {
		t.Fatal(dto.Access)
	}
	if len(dto.Access.Issues) == 0 || !strings.Contains(strings.Join(dto.Access.Issues, ";"), "Bilibili") {
		t.Fatal(dto.Access.Issues)
	}
	if !reflect.DeepEqual(dto.Allow, []string{"Google"}) {
		t.Fatalf("compat allow = %#v", dto.Allow)
	}
}
