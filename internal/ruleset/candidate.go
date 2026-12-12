package ruleset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	upstreamRepo      = "blackmatrix7/ios_rule_script"
	upstreamCommitURL = "https://api.github.com/repos/" + upstreamRepo + "/git/ref/heads/master"
	upstreamRawBase   = "https://raw.githubusercontent.com/" + upstreamRepo + "/"
	defaultSamples    = 10
	maxSamples        = 25 // per service and direction
	maxTotalSamples   = 100
)

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// CheckOptions configures preview samples and optionally supplies a transport.
// SampleLimit defaults to 10, is capped at 25, and if negative disables samples.
// Client's transport is trusted; redirects are always rejected to keep the pin.
type CheckOptions struct {
	SampleLimit int
	Client      *http.Client
}

// Candidate is a preview and private, process-local staging generation. Its
// exported fields describe the result; the transaction uses private state.
type Candidate struct {
	Commit   string        `json:"commit"`
	Dir      string        `json:"-"`
	Services []ServiceDiff `json:"services"`

	dir, live string
	plans     []servicePlan
}

// ServiceDiff reports distinct entries rather than equivalent match coverage.
// Manual services are not compared or included in the replacement plan.
type ServiceDiff struct {
	Name      string               `json:"name"`
	Status    string               `json:"status"` // changed, unchanged, missing, or manual
	Added     EntryDiff            `json:"added"`
	Removed   EntryDiff            `json:"removed"`
	Omissions []ConversionOmission `json:"omissions,omitempty"`
}

// ConversionOmission counts upstream directives dropped entirely or modifiers
// not carried into the output. This is not a delta or a coverage measurement.
type ConversionOmission struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

type EntryDiff struct {
	Count   int         `json:"count"`
	Samples []RuleEntry `json:"samples,omitempty"`
}

type RuleEntry struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// CheckCandidate fetches the complete selection at one immutable GitHub commit.
// It never writes liveDir. stageRoot must already exist and be private to the
// caller, outside liveDir. A failed check discards the entire generation.
func CheckCandidate(ctx context.Context, liveDir, stageRoot string, names []string, opts CheckOptions) (_ *Candidate, err error) {
	names, err = Validate(names)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	ctx, cancel := context.WithTimeout(ctx, ensureTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	live, err := canonicalPath(liveDir)
	if err != nil {
		return nil, fmt.Errorf("resolve live rules directory: %w", err)
	}
	root, err := canonicalPath(stageRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve stage root: %w", err)
	}
	rel, err := filepath.Rel(live, root)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return nil, errors.New("stage root must be outside the live rules directory")
	}
	c := &Candidate{live: live, Services: make([]ServiceDiff, 0, len(names))}
	c.dir, err = os.MkdirTemp(root, "service-rules-")
	if err != nil {
		return nil, err
	}
	c.Dir = c.dir
	defer func() {
		if err != nil {
			err = errors.Join(err, c.Cleanup())
		}
	}()
	if len(names) == 0 {
		return c, nil
	}

	// Classify local overrides before resolving the pin or fetching sources.
	// An all-manual selection has no upstream dependency.
	type upstreamService struct {
		index    int
		base     ruleSnapshot
		previous *domainSet
	}
	var upstream []upstreamService
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		base, previous, err := inspectLive(live, name)
		if err != nil {
			return nil, fmt.Errorf("inspect live rule %s: %w", name, err)
		}
		c.Services = append(c.Services, ServiceDiff{Name: name})
		if base.status == "manual" {
			c.Services[i].Status = "manual"
			continue
		}
		upstream = append(upstream, upstreamService{i, base, previous})
	}
	if len(upstream) == 0 {
		return c, nil
	}

	client := http.Client{Timeout: downloadTimeout}
	if opts.Client != nil {
		client = *opts.Client
		if client.Timeout <= 0 || client.Timeout > downloadTimeout {
			client.Timeout = downloadTimeout
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	commitBudget := int64(1 << 20)
	data, err := fetch(ctx, &client, upstreamCommitURL, &commitBudget)
	if err != nil {
		return nil, fmt.Errorf("resolve upstream rules commit: %w", err)
	}
	var ref struct {
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	if json.Unmarshal(data, &ref) != nil || ref.Object.Type != "commit" || !fullCommit.MatchString(ref.Object.SHA) {
		return nil, errors.New("GitHub did not return a full upstream commit SHA")
	}
	c.Commit = ref.Object.SHA
	limit := opts.SampleLimit
	if limit == 0 {
		limit = defaultSamples
	}
	limit = min(limit, maxSamples)
	samples, remaining := maxTotalSamples, int64(maxTotalDownloadSize)
	for _, service := range upstream {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := names[service.index]
		base, previous := service.base, service.previous
		item, _ := itemOf(name)
		next, err := fetchPinned(ctx, &client, ref.Object.SHA, item, &remaining)
		if err != nil {
			return nil, err
		}
		out, err := compiledData(next)
		if err != nil {
			return nil, fmt.Errorf("compile candidate %s: %w", name, err)
		}
		diff := ServiceDiff{Name: name,
			Added:   diffEntries(next, previous, limit, &samples),
			Removed: diffEntries(previous, next, limit, &samples),
		}
		for _, kind := range sortedKeys(next.skipped) {
			diff.Omissions = append(diff.Omissions, ConversionOmission{Kind: kind, Count: next.skipped[kind]})
		}
		switch {
		case base.status == "missing":
			diff.Status = "missing"
		case diff.Added.Count+diff.Removed.Count != 0:
			diff.Status = "changed"
		default:
			diff.Status = "unchanged"
		}
		plan, err := stageRule(c.dir, name, ref.Object.SHA, base, out)
		if err != nil {
			return nil, fmt.Errorf("stage rule %s: %w", name, err)
		}
		c.plans = append(c.plans, plan)
		c.Services[service.index] = diff
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c, nil
}

func fetchPinned(ctx context.Context, client *http.Client, sha string, item Item, remaining *int64) (*domainSet, error) {
	merged := newDomainSet()
	for _, file := range sourceNames(item) {
		url := upstreamRawBase + sha + "/rule/Surge/" + file + "/" + file + listExt
		if *remaining <= 0 {
			return nil, errors.New("service-rule download budget exhausted")
		}
		data, err := fetch(ctx, client, url, remaining)
		if err == nil {
			err = checkPayload(data)
		}
		if err != nil {
			return nil, fmt.Errorf("fetch %s source %s at %s: %w", item.Name, file, sha, err)
		}
		set, err := parseSurgeList(data)
		if err != nil {
			return nil, fmt.Errorf("parse %s source %s: %w", item.Name, file, err)
		}
		if set.ruleCount() == 0 {
			return nil, fmt.Errorf("%s source %s has no supported rules", item.Name, file)
		}
		merged.absorb(set)
	}
	return normalizeEntries(merged), nil
}

// canonicalPath resolves symlinks, including above a not-yet-created live dir.
func canonicalPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty directory path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	// Don't treat an existing dangling symlink as a missing path component.
	if _, statErr := os.Lstat(abs); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	parent, err := canonicalPath(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// Cleanup discards the staged generation. The parent must first finish reading
// or copying the files it needs for its transaction.
func (c *Candidate) Cleanup() error {
	if c == nil || c.dir == "" {
		return nil
	}
	return os.RemoveAll(c.dir)
}
