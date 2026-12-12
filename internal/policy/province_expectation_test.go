package policy

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestActiveProvinceExpectationDistinguishesNeverInstalledFromLost(t *testing.T) {
	p := newTestService(t)
	embedded, err := p.ProvinceSnapshot()
	if err != nil || embedded.Metadata() != geo.Metadata() {
		t.Fatalf("clean install cannot use embedded snapshot: %v", err)
	}
	path := filepath.Join(p.appDir, ProvinceSnapshotFilename)
	marker := filepath.Join(p.appDir, ProvinceExpectationFilename)
	encode := func() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = embedded.WriteTo(f)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	encode()
	if _, err := p.activeProvinceSnapshot(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("legacy install did not persist its expectation: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ProvinceSnapshot(); !errors.Is(err, errProvinceUnavailable) || !strings.Contains(err.Error(), "缺少") {
		t.Fatalf("lost active snapshot silently fell back: %v", err)
	}
	writeLifecycle(t, path, "corrupt")
	if _, err := p.ProvinceSnapshot(); !errors.Is(err, errProvinceUnavailable) || strings.Contains(err.Error(), "缺少") {
		t.Fatalf("corrupt snapshot not distinguished from missing: %v", err)
	}
	encode()
	if _, err := p.ProvinceSnapshot(); err != nil {
		t.Fatalf("matching trusted snapshot not accepted after replacement: %v", err)
	}
	writeLifecycle(t, marker, "corrupt")
	if _, err := p.ProvinceSnapshot(); !errors.Is(err, errProvinceUnavailable) {
		t.Fatalf("corrupt expectation silently ignored: %v", err)
	}
}

func TestLegacyArchiveDetectsMissingExternalAtEmbeddedCommit(t *testing.T) {
	p := newTestService(t)
	body := []byte(`{"Active":"` + geo.Metadata().SourceCommit + `","Files":[{"Name":"` + ProvinceSnapshotFilename + `","After":{"Absent":false}}]}`)
	digest := sha256.Sum256(body)
	writeLifecycle(t, filepath.Join(p.appDir, ".rule-data-provinces.json"), string(append(digest[:], body...)))
	if _, err := p.ProvinceSnapshot(); !errors.Is(err, errProvinceUnavailable) {
		t.Fatalf("legacy active snapshot loss ignored: %v", err)
	}
}

func TestProvinceUnavailableDoesNotBlockUnrelatedPolicyOrStartup(t *testing.T) {
	p, _, conf := lifecyclePolicy(t)
	writeLifecycle(t, p.nodesFile, `[{"id":1,"type":"shadowsocks","port":31001,"provinces":["广东"]},{"id":2,"type":"shadowsocks","port":31002},{"id":3,"type":"shadowsocks","port":31003}]`)
	writeLifecycle(t, filepath.Join(p.appDir, ProvinceSnapshotFilename), "corrupt")
	ctx := context.Background()
	if err := p.UpsertConfig(ctx, Config{NodeID: "2", Paused: true, RateLimitEnabled: true, RateLimitMbps: 5}); err != nil {
		t.Fatal(err)
	}
	if err := p.EnforceStartup(ctx, conf); err != nil {
		t.Fatalf("unrelated listeners may start when restricted ports are confirmed isolated: %v", err)
	}
	if p.ProvinceStatus("1", []string{"广东"}) != "error" || p.ProvinceStatus("2", nil) != "applied" {
		t.Fatal("degraded data incorrectly reported for unaffected policy")
	}
	b, _ := os.ReadFile(p.PolicyConfPath())
	for _, must := range []string{"tcp dport 31001 ip saddr != @prov_1_v4 drop", "tcp dport 31001 ip6 saddr != @prov_1_v6 drop", "tcp dport @paused_ports drop", "tcp dport 31002 limit rate over", "elements = { 31002 }"} {
		if !strings.Contains(string(b), must) {
			t.Errorf("missing expected rule: %s", must)
		}
	}
	if strings.Contains(string(b), "31003") || len(p.provCache["1"]) != 0 {
		t.Fatal("unrestricted node misclassified or restricted node has a fallback allow list")
	}
	if err := p.Reconcile(ctx); !errors.Is(err, errProvinceUnavailable) {
		t.Fatalf("degraded data hidden from background health: %v", err)
	}
	// Removing the last restriction must not require restoring a damaged snapshot.
	next := []byte(`[{"id":1,"type":"shadowsocks","port":31001},{"id":2,"type":"shadowsocks","port":31002},{"id":3,"type":"shadowsocks","port":31003}]`)
	if _, err := nodes.ValidateToolNodes(next); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyNodeFiles(ctx, conf, next, nil, nil); err != nil || p.TransitionPending() {
		t.Fatalf("removal blocked by unavailable snapshot: %v", err)
	}
	if p.ProvinceStatus("1", nil) != "applied" {
		t.Fatal("unrestricted status not confirmed after removal")
	}
}
