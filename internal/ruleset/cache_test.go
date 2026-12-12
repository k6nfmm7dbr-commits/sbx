package ruleset

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestCachedParsesWholeSource(t *testing.T) {
	cases := []struct {
		body  string
		valid bool
	}{
		{`{"version":5,"rules":[{"domain":["a.example"]}]}`, true},
		{` {"version":5,"rules":[{"domain_suffix":"example.com"}]} `, true},
		{`{"version":5,"rules":[{"type":"logical","mode":"and","rules":[{"domain":"a.example"},{"port":443}]}]}`, true},
		{`{"version":5,"rules":[{"ip_cidr":["192.0.2.0/24","2001:db8::/32"]}]}`, true},
		{`{`, false}, {`{"version":5,"rules":[`, false},
		{`{"version":5,"rules":[]}`, false}, {`{}`, false},
		{`{"version":99,"rules":[{"domain":["a.example"]}]}`, false},
		{`{"version":5,"rules":[{}]}`, false},
		{`{"version":5,"rules":[{"domain":[1]}]}`, false},
		{`{"version":5,"rules":[{"domain":[]}]}`, false},
		{`{"version":5,"rules":[{"ip_cidr":["not-an-ip"]}]}`, false},
		{`{"version":5,"rules":[{"domain_regex":["["]}]}`, false},
		{`{"version":5,"rules":[{"domain":["x"]}]} {}`, false},
		{`{"version":5,"rules":[{"unknown":["x"]}]}`, false},
		{`{"version":5,"rules":[{"type":"logical","mode":"or","rules":[]}]}`, false},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		if err := os.WriteFile(FilePath(dir, "Google"), []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := Cached(dir, "Google"); got != tc.valid {
			t.Errorf("Cached(%s) = %v, want %v", tc.body, got, tc.valid)
		}
		if got := CachedSet(dir)["Google"]; got != tc.valid {
			t.Errorf("CachedSet(%s) = %v, want %v", tc.body, got, tc.valid)
		}
	}
}

func TestCachedRejectsOversizeAndSymlink(t *testing.T) {
	dir := t.TempDir()
	path := FilePath(dir, "Google")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxCompiledSize+1); err != nil {
		t.Fatal(err)
	}
	if Cached(dir, "Google") {
		t.Fatal("oversized cache must not be ready")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	other := FilePath(dir, "Other")
	if err := os.WriteFile(other, []byte(`{"version":5,"rules":[{"domain":"a.example"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if Cached(dir, "Google") {
		t.Fatal("symlink cache must not be ready")
	}
}

func TestEnsureDoesNotOverwriteInvalidCachedFile(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; _, _ = w.Write(surgeBody("new.example")) }))
	defer srv.Close()
	t.Setenv("SBX_RULESET_BASE", srv.URL)
	dir := t.TempDir()
	path := FilePath(dir, "Google")
	original := []byte(`{"version":5,"rules":[`)
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(context.Background(), dir, []string{"Google"}); err == nil {
		t.Fatal("corrupt cache must fail")
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(original) || hits != 0 {
		t.Fatalf("cache overwritten or network attempted: %q hits=%d", got, hits)
	}
}

func TestManualReadFailureDoesNotFallBackToNetwork(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; _, _ = w.Write(surgeBody("new.example")) }))
	defer srv.Close()
	t.Setenv("SBX_RULESET_BASE", srv.URL)
	dir := t.TempDir()
	if err := os.Mkdir(ListPath(dir, "Google"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(context.Background(), dir, []string{"Google"}); err == nil {
		t.Fatal("manual read must fail")
	}
	if hits != 0 {
		t.Fatalf("unexpected network hits: %d", hits)
	}
}

func TestDownloadTotalBudgetAndCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("123456")) }))
	defer srv.Close()
	remaining := int64(5)
	if _, err := fetch(context.Background(), srv.Client(), srv.URL, &remaining); err == nil || remaining != 0 {
		t.Fatalf("err=%v remaining=%d", err, remaining)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Ensure(ctx, t.TempDir(), []string{"Google"}); err == nil {
		t.Fatal("cancelled ensure must fail")
	}
}

func TestInvalidConvertedCIDRNotPublished(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ListPath(dir, "Google"), []byte("IP-CIDR,invalid/no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, err := CompileManual(context.Background(), dir, "Google")
	if !found || err == nil || !strings.Contains(err.Error(), "无效") {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if _, err := os.Stat(FilePath(dir, "Google")); !os.IsNotExist(err) {
		t.Fatalf("invalid output exists: %v", err)
	}
}
