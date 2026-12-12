package ruleset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

type candidateTransport func(*http.Request) (*http.Response, error)

func (f candidateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixtureResponse(code int, text string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(text))}
}

func pinnedPath(file string) string {
	return upstreamRawBase + testSHA + "/rule/Surge/" + file + "/" + file + ".list"
}

func fixtureClient(t *testing.T, sources map[string]string) (*http.Client, *[]string) {
	t.Helper()
	var urls []string
	client := &http.Client{Transport: candidateTransport(func(r *http.Request) (*http.Response, error) {
		u := r.URL.String()
		urls = append(urls, u)
		if u == upstreamCommitURL {
			return fixtureResponse(200, fmt.Sprintf(`{"object":{"type":"commit","sha":%q}}`, testSHA)), nil
		}
		for file, body := range sources {
			if u == pinnedPath(file) {
				return fixtureResponse(200, body), nil
			}
		}
		return fixtureResponse(404, "unexpected URL"), nil
	})}
	return client, &urls
}

func fixtureWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixtureManaged(t *testing.T, dir, name, body string) {
	t.Helper()
	fixtureWrite(t, FilePath(dir, name), body)
	fixtureWrite(t, provenancePath(dir, name), string(provenanceData("", []byte(body))))
}

func TestCandidatePinnedDiffAndTransaction(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	previous := `{"rules":[{"domain":["same.test","old.test"]},{"domain_suffix":["example.test"]},{"ip_cidr":["192.0.2.99/24","2001:0db8::1","198.51.100.1/32"]}],"version":5}`
	fixtureManaged(t, live, "Google", previous)
	fixtureWrite(t, FilePath(live, "YouTube"), `{"version":5,"rules":[{"domain":["manual.test"]}]}`)
	fixtureWrite(t, ListPath(live, "Apple"), "DOMAIN,manual-apple.test")
	fixtureWrite(t, FilePath(live, "Netflix"), "unselected")
	sources := map[string]string{
		"Google": "DOMAIN,NEW.test.\nDOMAIN,SAME.TEST\nDOMAIN,new.test\nDOMAIN-SUFFIX,*.EXAMPLE.TEST\nIP-CIDR,192.0.2.0/24,no-resolve\nIP-CIDR6,2001:db8::1/128\nIP-CIDR,203.0.113.99/24",
	}
	ai, _ := itemOf("AI")
	for _, name := range ai.Sources {
		sources[name] = "DOMAIN," + name + ".test"
	}
	client, urls := fixtureClient(t, sources)
	t.Setenv("SBX_RULESET_BASE", "https://mirror.test")
	names := []string{"YouTube", "Google", "Apple", "AI", "Google"}
	c, err := CheckCandidate(context.Background(), live, stage, names, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Cleanup() })
	wantURLs := []string{upstreamCommitURL}
	for _, name := range append(append([]string{}, ai.Sources...), "Google") {
		wantURLs = append(wantURLs, pinnedPath(name))
	}
	if c.Commit != testSHA || !reflect.DeepEqual(*urls, wantURLs) {
		t.Fatalf("pin=%q URLs=%v", c.Commit, *urls)
	}
	statuses := []string{"missing", "manual", "changed", "manual"}
	for i, s := range c.Services {
		if s.Status != statuses[i] {
			t.Errorf("%s status = %s", s.Name, s.Status)
		}
	}
	if len(c.Services) != 4 || c.Services[0].Added.Count != len(ai.Sources) {
		t.Fatalf("services: %+v", c.Services)
	}
	d := c.Services[2]
	wantAdded := EntryDiff{2, []RuleEntry{{"domain", "new.test"}, {"ip_cidr", "203.0.113.0/24"}}}
	wantRemoved := EntryDiff{2, []RuleEntry{{"domain", "old.test"}, {"ip_cidr", "198.51.100.1/32"}}}
	if !reflect.DeepEqual(d.Added, wantAdded) || !reflect.DeepEqual(d.Removed, wantRemoved) {
		t.Fatalf("diff: %+v", d)
	}
	if got, _ := os.ReadFile(FilePath(live, "Google")); string(got) != previous {
		t.Fatal("check changed live file")
	}
	if _, err := os.Stat(FilePath(live, "AI")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("check created an active file")
	}
	if _, err := os.Stat(FilePath(c.Dir, "YouTube")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged a manual replacement")
	}
	changes, err := c.Changes(live)
	if err != nil || len(changes) != 4 {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
	// Simulate a parent copying all plan members, using only fixture directories.
	for _, ch := range changes {
		data, err := os.ReadFile(ch.Source)
		if err != nil {
			t.Fatal(err)
		}
		fixtureWrite(t, ch.Target, string(data))
	}
	if _, err := c.Changes(live); err == nil {
		t.Fatal("applied candidate should be stale")
	}
	c2, err := CheckCandidate(context.Background(), live, stage, names, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Cleanup()
	if got, err := c2.Changes(live); err != nil || len(got) != 0 {
		t.Fatalf("same commit not a no-op: %v %v", got, err)
	}
	if c2.Services[0].Status != "unchanged" || c2.Services[2].Status != "unchanged" {
		t.Fatalf("services: %+v", c2.Services)
	}
}

func TestCandidatePreservesUnprovenData(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	fixtureManaged(t, live, "Apple", `{"version":5,"rules":[{"domain":["old.test"]}]}`)
	fixtureWrite(t, FilePath(live, "Apple"), `{"version":5,"rules":[{"domain":["edited.test"]}]}`)
	fixtureWrite(t, provenancePath(live, "Google"), "orphan; do not replace")
	if err := os.Symlink(filepath.Join(live, "not-found"), FilePath(live, "YouTube")); err != nil {
		t.Fatal(err)
	}
	client, _ := fixtureClient(t, map[string]string{"Apple": "DOMAIN,new.test", "Google": "DOMAIN,new.test", "YouTube": "DOMAIN,new.test"})
	c, err := CheckCandidate(context.Background(), live, stage, []string{"Apple", "Google", "YouTube"}, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Cleanup()
	for _, d := range c.Services {
		if d.Status != "manual" {
			t.Fatalf("unexpected diff %+v", d)
		}
	}
	if got, err := c.Changes(live); err != nil || len(got) != 0 {
		t.Fatalf("unproven files were planned: %v %v", got, err)
	}
}

func TestCandidateStaleAndTamperedPlansFailClosed(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	client, _ := fixtureClient(t, map[string]string{"Apple": "DOMAIN,new.test"})
	c, err := CheckCandidate(context.Background(), live, stage, []string{"Apple"}, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Cleanup()
	p := ListPath(live, "Apple")
	fixtureWrite(t, p, "DOMAIN,manual.test")
	if got, err := c.Changes(live); err == nil || len(got) != 0 {
		t.Fatalf("accepted new manual file: %v %v", got, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, FilePath(c.Dir, "Apple"), `{"version":5,"rules":[{"domain":["tampered.test"]}]}`)
	if got, err := c.Changes(live); err == nil || len(got) != 0 {
		t.Fatalf("accepted tampered stage: %v %v", got, err)
	}
}

func TestCandidateFailureDiscardsWholeGeneration(t *testing.T) {
	for _, bad := range []struct{ name, body string }{
		{"missing source", ""}, {"unsupported source", "PROCESS-NAME,ignored"}, {"invalid CIDR", "IP-CIDR,not-an-ip"},
	} {
		t.Run(bad.name, func(t *testing.T) {
			live, stage := filepath.Join(t.TempDir(), "missing"), t.TempDir()
			sources := map[string]string{"Apple": "DOMAIN,apple.test"}
			if bad.body != "" {
				sources["YouTube"] = bad.body
			}
			client, _ := fixtureClient(t, sources)
			c, err := CheckCandidate(context.Background(), live, stage, []string{"Apple", "YouTube"}, CheckOptions{Client: client})
			if c != nil || err == nil {
				t.Fatalf("accepted failed check: %v %v", c, err)
			}
			if entries, err := os.ReadDir(stage); err != nil || len(entries) != 0 {
				t.Fatalf("stage leaked: %v %v", entries, err)
			}
			if _, err := os.Stat(live); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("check created live dir: %v", err)
			}
		})
	}
}

func TestCandidateRejectsInvalidCommitAndRedirect(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		live, stage := t.TempDir(), t.TempDir()
		requests := 0
		client := &http.Client{Transport: candidateTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if requests == 1 && redirect {
				res := fixtureResponse(302, "")
				res.Header.Set("Location", "https://mirror.test/unpinned")
				return res, nil
			}
			return fixtureResponse(200, `{"object":{"type":"commit","sha":"master"}}`), nil
		})}
		c, err := CheckCandidate(context.Background(), live, stage, []string{"Apple"}, CheckOptions{Client: client})
		if c != nil || err == nil || requests != 1 {
			t.Fatalf("candidate=%v error=%v requests=%d", c, err, requests)
		}
	}
}

func TestCandidateSampleLimitAndDeterminism(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	var lines strings.Builder
	for i := 99; i >= 0; i-- {
		fmt.Fprintf(&lines, "DOMAIN,entry-%02d.test\n", i)
	}
	files := map[string]string{}
	names := []string{"Google", "Apple", "Netflix", "Discord", "YouTube"}
	for _, name := range names {
		files[name] = lines.String()
	}
	client, _ := fixtureClient(t, files)
	for _, limit := range []int{1000, -1} {
		c, err := CheckCandidate(context.Background(), live, stage, names, CheckOptions{Client: client, SampleLimit: limit})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Cleanup()
		for i, svc := range c.Services {
			want := 0
			if limit > 0 && i < 4 {
				want = 25
			}
			if svc.Added.Count != 100 || len(svc.Added.Samples) != want {
				t.Fatalf("samples: %+v", svc)
			}
			for j, sample := range svc.Added.Samples {
				if sample.Value != fmt.Sprintf("entry-%02d.test", j) {
					t.Fatalf("sample %d: %+v", j, sample)
				}
			}
		}
	}
}

func TestCandidateEmptySelectionAndUnsafeStage(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	inside := filepath.Join(live, "inside")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(stage, "alias")
	if err := os.Symlink(inside, alias); err != nil {
		t.Fatal(err)
	}
	client, urls := fixtureClient(t, nil)
	if c, err := CheckCandidate(context.Background(), live, alias, nil, CheckOptions{Client: client}); c != nil || err == nil {
		t.Fatalf("allowed nested stage: %v %v", c, err)
	}
	c, err := CheckCandidate(context.Background(), live, stage, nil, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Cleanup()
	if c.Commit != "" || len(c.Services) != 0 || len(*urls) != 0 {
		t.Fatalf("unexpected empty check: %+v, urls=%v", c, *urls)
	}
	if changes, err := c.Changes(live); err != nil || len(changes) != 0 {
		t.Fatalf("unexpected changes: %v %v", changes, err)
	}
}

func TestEnsureBuildMarksOnlyDefaultUpstream(t *testing.T) {
	for _, base := range []string{"", "https://mirror.test"} {
		t.Setenv("SBX_RULESET_BASE", base)
		dir := t.TempDir()
		client := &http.Client{Transport: candidateTransport(func(r *http.Request) (*http.Response, error) {
			return fixtureResponse(200, "DOMAIN,google.test"), nil
		})}
		item, _ := itemOf("Google")
		budget := int64(maxTotalDownloadSize)
		if err := build(context.Background(), client, dir, item, &budget); err != nil {
			t.Fatal(err)
		}
		state, _, err := inspectLive(dir, item.Name)
		want := "managed"
		if base != "" {
			want = "manual"
		}
		if state.status != want || err != nil {
			t.Fatalf("base=%q status=%q err=%v", base, state.status, err)
		}
	}
}

func TestAllManualCandidateDoesNotContactUpstream(t *testing.T) {
	live, stage := t.TempDir(), t.TempDir()
	fixtureWrite(t, ListPath(live, "Google"), "DOMAIN,manual.test")
	client := &http.Client{Transport: candidateTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("all-manual check contacted upstream")
		return nil, errors.New("unexpected request")
	})}
	c, err := CheckCandidate(context.Background(), live, stage, []string{"Google"}, CheckOptions{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Cleanup()
	if c.Commit != "" || len(c.Services) != 1 || c.Services[0].Status != "manual" {
		t.Fatalf("unexpected manual preview: %+v", c)
	}
	if changes, err := c.Changes(live); err != nil || len(changes) != 0 {
		t.Fatalf("unexpected replacement plan: %v, %v", changes, err)
	}
}
