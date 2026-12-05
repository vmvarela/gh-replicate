package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/cli/go-gh/v2/pkg/auth"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

type repository struct {
	Description   string `json:"description"`
	Homepage      string `json:"homepage"`
	DefaultBranch string `json:"default_branch,omitempty"`
}

type label struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type release struct {
	ID              int64   `json:"id"`
	TagName         string  `json:"tag_name"`
	TargetCommitish string  `json:"target_commitish"`
	Name            string  `json:"name"`
	Body            string  `json:"body"`
	Draft           bool    `json:"draft"`
	Prerelease      bool    `json:"prerelease"`
	Assets          []asset `json:"assets"`
}

type asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	State  string `json:"state"`
	Digest string `json:"digest"`
	URL    string `json:"url"`
}

// side is one endpoint's credentials: an already-authenticated gh account or
// the inherited one. login is set only when an account was requested.
type side struct {
	client     *api.RESTClient
	httpClient *http.Client
	token      string
	login      string
	credential string
}

type replicator struct {
	cacheLock *os.File
	cacheDir  string
	// targetID keys the destination lock and the asset journal by repository
	// identity; run() sets it from preflight, direct callers leave it 0.
	targetID int64
	// journal is the destination journal syncReleases opened for the whole
	// release sync; syncAssets reuses it instead of locking it a second time.
	journal *assetJournal
	source  side
	target  side
	ctx     context.Context
	timeout time.Duration
	dryRun  bool
}

// components selects what a run replicates; releases need refs because
// release tags must exist in the destination.
type components struct{ refs, metadata, labels, releases bool }

func parseComponents(v string) (components, error) {
	var c components
	if strings.TrimSpace(v) == "" {
		return components{true, true, true, true}, nil
	}
	for _, name := range strings.Split(v, ",") {
		switch strings.TrimSpace(name) {
		case "refs":
			c.refs = true
		case "metadata":
			c.metadata = true
		case "labels":
			c.labels = true
		case "releases":
			c.releases = true
		default:
			return c, fmt.Errorf("unknown component %q; use refs, metadata, labels or releases", name)
		}
	}
	if c.releases && !c.refs {
		return c, errors.New("component releases requires refs")
	}
	return c, nil
}

func (c components) String() string {
	var sel, omit []string
	for _, e := range []struct {
		n  string
		on bool
	}{{"refs", c.refs}, {"metadata", c.metadata}, {"labels", c.labels}, {"releases", c.releases}} {
		if e.on {
			sel = append(sel, e.n)
		} else {
			omit = append(omit, e.n)
		}
	}
	o := "none"
	if len(omit) > 0 {
		o = strings.Join(omit, ",")
	}
	return "selected: " + strings.Join(sel, ",") + "; skipped: " + o
}

type plan struct {
	repository     repository
	topics         []string
	labels         []label
	sourceReleases []release
	targetReleases []release
	latest         string
	targetID       int64
	targetFullName string
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// errOffHostLink reports a pagination link that would steer the authenticated
// GET away from GitHub.
var errOffHostLink = errors.New("pagination next link points off github.com")

// gitRemote is the URL the bare clone and its destination remote use.
var gitRemote = func(ownerRepo string) string { return "https://github.com/" + ownerRepo + ".git" }

func run(args []string) error {
	flags := flag.NewFlagSet("gh replicate", flag.ContinueOnError)
	dryRun := flags.Bool("dry-run", false, "inspect replication without changing the destination")
	timeout := flags.Duration("timeout", 30*time.Minute, "timeout per Git command or HTTP request")
	sourceAccount := flags.String("source-account", "", "authenticated gh account login used to read the source")
	targetAccount := flags.String("target-account", "", "authenticated gh account login used to write the destination")
	selected := flags.String("components", "refs,metadata,labels,releases", "comma-separated components to replicate: refs, metadata, labels, releases")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 2 {
		return errors.New("usage: gh replicate [--dry-run] [--components LIST] [--timeout 30m] [--source-account LOGIN] [--target-account LOGIN] SOURCE TARGET")
	}
	if *timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	comp, err := parseComponents(*selected)
	if err != nil {
		return err
	}
	source, target := flags.Arg(0), flags.Arg(1)
	if !validRepo(source) || !validRepo(target) {
		return errors.New("repositories must use OWNER/REPO format")
	}
	if strings.EqualFold(source, target) {
		return errors.New("source and target must be different repositories")
	}
	host, _ := auth.DefaultHost()
	if host != "github.com" {
		return errors.New("only github.com is supported; set GH_HOST=github.com")
	}
	ctx, cancel := interruptContext()
	defer cancel()
	src, err := newSide("source", *sourceAccount, *timeout)
	if err != nil {
		return err
	}
	dst, err := newSide("target", *targetAccount, *timeout)
	if err != nil {
		return err
	}
	r := &replicator{source: src, target: dst, ctx: ctx, timeout: *timeout, dryRun: *dryRun}
	fmt.Fprintf(os.Stderr, "Source: %s -> Target: %s\nComponents %s\n", source, target, comp)
	if comp.refs {
		fmt.Fprintln(os.Stderr, "Warning: matching refs will be overwritten in the target.")
	}
	if comp.metadata && !comp.refs {
		fmt.Fprintln(os.Stderr, "Warning: metadata sets the source default branch without refs; it fails if the destination lacks that branch.")
	}
	p, err := r.preflight(source, target)
	if err != nil {
		return err
	}
	// One destination lock for the whole run, keyed by repository ID so every
	// spelling of the target serializes. Preflight is read-only, so the lock is
	// taken before the first write; r.cacheLock then travels to every git child
	// so an orphaned push keeps holding the destination lock until it exits.
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("locate cache directory: %w", err)
	}
	r.cacheDir = cacheDir
	r.targetID = p.targetID
	if err := os.MkdirAll(filepath.Join(cacheDir, "gh-replicate", "git-v1"), 0700); err != nil {
		return fmt.Errorf("create cache directory: %w", err)
	}
	lock, err := lockCache(destinationLockPath(cacheDir, p.targetID))
	if err != nil {
		return err
	}
	defer lock.Close()
	r.cacheLock = lock
	if comp.refs {
		if err := r.syncGit(source, target); err != nil {
			return err
		}
	}
	if comp.metadata {
		if err := r.syncMetadata(target, p); err != nil {
			return err
		}
	}
	if comp.labels {
		if err := r.syncLabels(target, p); err != nil {
			return err
		}
	}
	if comp.releases {
		if err := r.syncReleases(target, p); err != nil {
			return err
		}
	}
	if r.dryRun {
		fmt.Fprintln(os.Stderr, "Dry run complete; no destination changes made.")
	} else {
		fmt.Fprintln(os.Stderr, "Replication complete.")
	}
	return nil
}

// interruptContext stops the run on Ctrl-C or SIGTERM. SIGTERM is what kill,
// docker stop, timeout(1) and CI cancellation send; without it the children
// inherited from ctx keep running and hold the cache lock.
func interruptContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// newSide resolves one side's credentials without touching the active account,
// the global Git configuration or the credential store.
var newSide = newSideFromAccounts

func newSideFromAccounts(role, account string, timeout time.Duration) (side, error) {
	s := side{login: account}
	if account != "" {
		token, err := tokenForAccount(account)
		if err != nil {
			return side{}, fmt.Errorf("%s account %q: %w", role, account, err)
		}
		s.token = token
		s.credential = "gh auth token --user " + account
	} else {
		s.token, s.credential = auth.TokenForHost("github.com")
	}
	opts := api.ClientOptions{Host: "github.com", AuthToken: s.token, Timeout: timeout, Transport: retryTransport{base: http.DefaultTransport}}
	client, err := api.NewRESTClient(opts)
	if err != nil {
		return side{}, err
	}
	httpClient, err := api.NewHTTPClient(opts)
	if err != nil {
		return side{}, err
	}
	s.client, s.httpClient = client, httpClient
	return s, nil
}

// call is the only JSON write path; dry runs never send mutating HTTP requests.
func (r *replicator) call(s side, method, path string, body io.Reader, out any) error {
	if r.dryRun && method != http.MethodGet {
		fmt.Fprintf(os.Stderr, "  Would %s %s\n", method, path)
		return nil
	}
	return s.client.DoWithContext(r.ctx, method, path, body, out)
}

// identify proves which account a side actually acts as. Without a requested
// account the login is reported but not enforced, so the inherited path keeps
// working with tokens that cannot read /user.
func (r *replicator) identify(role string, s side) (string, error) {
	var user struct {
		Login string `json:"login"`
	}
	if err := r.call(s, "GET", "user", nil, &user); err != nil {
		if s.login == "" {
			fmt.Fprintf(os.Stderr, "  %s identity unavailable: %v\n", role, err)
			return "", nil
		}
		return "", fmt.Errorf("%s identity for account %q: %w", role, s.login, err)
	}
	if s.login != "" && !strings.EqualFold(user.Login, s.login) {
		return "", fmt.Errorf("%s token authenticates as %q, not the requested account %q; nothing was changed", role, user.Login, s.login)
	}
	return user.Login, nil
}

// verifyIdentities runs before the clone and before any write.
func (r *replicator) verifyIdentities() error {
	src, err := r.identify("source", r.source)
	if err != nil {
		return err
	}
	dst, err := r.identify("target", r.target)
	if err != nil {
		return err
	}
	if src != "" && src == dst {
		fmt.Fprintf(os.Stderr, "Identity: %s (%s) for both sides\n", src, r.source.credential)
		return nil
	}
	if src != "" {
		fmt.Fprintf(os.Stderr, "Source identity: %s (%s)\n", src, r.source.credential)
	}
	if dst != "" {
		fmt.Fprintf(os.Stderr, "Target identity: %s (%s)\n", dst, r.target.credential)
	}
	return nil
}

// disableActions stops the destination from starting workflows when the push
// lands. The push itself cannot be suppressed, so a failure here is reported and
// never prevents the replication.
func (r *replicator) disableActions(target string) (disabled bool) {
	var permissions struct {
		Enabled bool `json:"enabled"`
	}
	if err := r.call(r.target, "GET", "repos/"+target+"/actions/permissions", nil, &permissions); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not check whether GitHub Actions are enabled in %s (%v), so this push may start its workflows. Check them in Settings > Actions > General > Actions permissions.\n", target, err)
		return false
	}
	if !permissions.Enabled {
		return false
	}
	if err := r.call(r.target, "PUT", "repos/"+target+"/actions/permissions", jsonBody(map[string]bool{"enabled": false}), nil); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: GitHub Actions are enabled in %s and could not be disabled (%v), so this replication can start its workflows. Disable them manually: Settings > Actions > General > Actions permissions > Disable actions > Save.\n", target, err)
		return false
	}
	if r.dryRun {
		return false
	}
	fmt.Fprintf(os.Stderr, "Disabled GitHub Actions in %s for a passive mirror.\n", target)
	return true
}

// enableActions undoes disableActions when the push fails, so a rejected push
// does not leave the destination's workflows off.
func (r *replicator) enableActions(target string) {
	// A SIGTERM or Ctrl-C cancels r.ctx while the push fails, and the restore
	// must not ride that context or it would always fail; dry runs still skip
	// the write because the clone keeps r.dryRun.
	clone := *r
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	clone.ctx = ctx
	if err := clone.call(r.target, "PUT", "repos/"+target+"/actions/permissions", jsonBody(map[string]bool{"enabled": true}), nil); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: GitHub Actions were disabled in %s and could not be re-enabled (%v). Re-enable them in Settings > Actions > General > Actions permissions.\n", target, err)
		return
	}
	fmt.Fprintf(os.Stderr, "Re-enabled GitHub Actions in %s after the failed push.\n", target)
}

func (r *replicator) preflight(source, target string) (*plan, error) {
	if err := r.verifyIdentities(); err != nil {
		return nil, err
	}
	p := &plan{}
	// A renamed repository keeps redirecting, so two names can be one repository.
	// Compare IDs before anything else, or the run would disable Actions on the
	// source and force-push onto it.
	var src, dst struct {
		repository
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	if err := r.call(r.source, "GET", "repos/"+source, nil, &src); err != nil {
		return nil, err
	}
	if err := r.call(r.target, "GET", "repos/"+target, nil, &dst); err != nil {
		return nil, err
	}
	if src.ID == 0 || dst.ID == 0 {
		return nil, fmt.Errorf("cannot read the repository IDs of %s and %s; refusing to replicate without proving they are different", source, target)
	}
	if src.ID == dst.ID {
		return nil, fmt.Errorf("%s and %s are the same repository (id %d); a renamed repository redirects to its new name, so replicating would overwrite the source", source, target, src.ID)
	}
	p.repository = src.repository
	p.targetID = dst.ID
	// The canonical full_name is a legacy journal key spelling: a previous
	// version keyed journals by the typed target, and the typed casing may not
	// match GitHub's.
	p.targetFullName = dst.FullName
	var srcTopics, dstTopics struct {
		Names []string `json:"names"`
	}
	if err := r.call(r.source, "GET", "repos/"+source+"/topics", nil, &srcTopics); err != nil {
		return nil, err
	}
	if err := r.call(r.target, "GET", "repos/"+target+"/topics", nil, &dstTopics); err != nil {
		return nil, err
	}
	var err error
	p.topics, err = unionTopics(srcTopics.Names, dstTopics.Names)
	if err != nil {
		return nil, err
	}
	p.labels, err = getAll[label](r, r.source, "repos/"+source+"/labels?per_page=100")
	if err != nil {
		return nil, err
	}
	p.sourceReleases, err = getAll[release](r, r.source, "repos/"+source+"/releases?per_page=100")
	if err != nil {
		return nil, err
	}
	p.targetReleases, err = getAll[release](r, r.target, "repos/"+target+"/releases?per_page=100")
	if err != nil {
		return nil, err
	}
	if err := uniqueTags(p.sourceReleases); err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	if err := uniqueTags(p.targetReleases); err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	var latest release
	if err := r.call(r.source, "GET", "repos/"+source+"/releases/latest", nil, &latest); err != nil {
		if !isNotFound(err) {
			return nil, err
		}
	} else {
		found := false
		for _, rel := range p.sourceReleases {
			if rel.ID == latest.ID && !rel.Draft && !rel.Prerelease {
				found = true
			}
		}
		if !found {
			return nil, errors.New("Latest changed during preflight; rerun to obtain a consistent snapshot")
		}
		p.latest = latest.TagName
	}
	return p, nil
}

func validRepo(s string) bool {
	p := strings.Split(s, "/")
	return len(p) == 2 && repoPart.MatchString(p[0]) && repoPart.MatchString(p[1]) && p[0] != "." && p[0] != ".." && p[1] != "." && p[1] != ".."
}

func (r *replicator) syncGit(source, target string) error {
	// The destination lock is taken in run() before any component runs, and
	// r.cacheLock travels with every git child, so an orphaned push keeps the
	// destination locked until the child exits. The incremental cache itself is
	// no longer used: the transfer runs in an ephemeral bare with isolated
	// config, so a hostile or stale cache cannot steer the fetch, scan or push.
	initCtx, cancel := context.WithTimeout(r.ctx, r.timeout)
	aux, err := newLFSAux(initCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("create ephemeral bare: %w", err)
	}
	defer aux.Close()

	fmt.Fprintf(os.Stderr, "  Fetching branches and tags from %s...\n", source)
	// Fetch must succeed on every run; never push a stale cache after failure.
	if err := r.lfsRun(r.ctx, aux, r.source, source, "fetch", "--prune", "--no-tags",
		gitRemote(source),
		"+refs/heads/*:refs/heads/*",
		"+refs/tags/*:refs/tags/*"); err != nil {
		return fmt.Errorf("fetch source: %w", err)
	}
	if err := aux.run(r.ctx, "--git-dir="+aux.Dir, "config", "remote.replicate-target.url", gitRemote(target)); err != nil {
		return fmt.Errorf("configure destination remote: %w", err)
	}

	if err := r.guardLFSScan(aux.Dir); err != nil {
		return err
	}
	refs, err := r.captureRefs(aux.Dir)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		fmt.Fprintln(os.Stderr, "  Source has no branches or tags; nothing to push.")
		return nil
	}
	inv, big, err := r.inventoryLFS(aux.Dir, refs)
	if err != nil {
		return err
	}

	if len(inv) > 0 {
		if !lfsTreeCancel {
			return errors.New("Git LFS transfer is not supported on this platform because cancellation cannot terminate all git-lfs processes")
		}
		if err := r.requireLFS(r.ctx, aux, r.source, source); err != nil {
			return err
		}
		if err := aux.pointHEADAbsent(r.ctx); err != nil {
			return err
		}
		if r.dryRun {
			fmt.Fprintf(os.Stderr, "  Would transfer %d Git LFS objects from %s to %s\n", len(inv), source, target)
		} else if err := r.transferLFS(r.ctx, aux, source, target, refs, inv, big); err != nil {
			return err
		}
	}

	disabled := r.disableActions(target)
	fmt.Fprintf(os.Stderr, "  Pushing branches and tags to %s...\n", target)
	err = r.pushRefs(aux, target)
	if err != nil && disabled {
		r.enableActions(target)
	}
	return err
}

// pushRefs publishes the snapshot with the same isolated per-side environment
// as the LFS transfer, so inherited config or env cannot redirect the push.
func (r *replicator) pushRefs(a *lfsAux, target string) error {
	args := []string{"push", "--atomic", "--force"}
	if r.dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, "replicate-target", "refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*")
	if err := r.lfsRun(r.ctx, a, r.target, target, args...); err != nil {
		return fmt.Errorf("push refs: %w", err)
	}
	return nil
}

func (r *replicator) syncMetadata(target string, p *plan) error {
	if err := r.call(r.target, "PATCH", "repos/"+target, jsonBody(p.repository), nil); err != nil {
		return fmt.Errorf("update metadata: %w", err)
	}
	if err := r.call(r.target, "PUT", "repos/"+target+"/topics", jsonBody(map[string]any{"names": p.topics}), nil); err != nil {
		return fmt.Errorf("update topics: %w", err)
	}
	return nil
}

func (r *replicator) syncLabels(target string, p *plan) error {
	for _, l := range p.labels {
		path := "repos/" + target + "/labels/" + url.PathEscape(l.Name)
		if r.dryRun {
			fmt.Fprintf(os.Stderr, "  Would upsert label %q\n", l.Name)
			continue
		}
		if err := r.call(r.target, "PATCH", path, jsonBody(l), nil); err != nil {
			if !isNotFound(err) {
				return fmt.Errorf("update label %q: %w", l.Name, err)
			}
			if err := r.call(r.target, "POST", "repos/"+target+"/labels", jsonBody(l), nil); err != nil {
				return fmt.Errorf("create label %q: %w", l.Name, err)
			}
		}
	}
	return nil
}

// journalAliases lists the legacy name-keyed journal files syncReleases may
// adopt under the canonical lock. A dry run must not merge or remove them, so
// it passes none.
func (r *replicator) journalAliases(target, fullName string) []string {
	if r.dryRun {
		return nil
	}
	return []string{target, strings.ToLower(target), fullName}
}

func (r *replicator) syncReleases(target string, p *plan) error {
	// Open the destination journal once for the whole release sync, keyed by
	// repository ID so every spelling of the target shares it; legacy
	// name-keyed journals are adopted under the same lock.
	journal, err := openJournal(r.cacheDir, p.targetID, r.journalAliases(target, p.targetFullName)...)
	if err != nil {
		return err
	}
	defer func() {
		r.journal = nil
		journal.Close() // #nosec G104 -- deferred release of the journal lock; save() already synced every entry
	}()
	r.journal = journal
	if !r.dryRun {
		live := make(map[int64]bool, len(p.targetReleases))
		for _, rel := range p.targetReleases {
			live[rel.ID] = true
		}
		if err := journal.prune(live); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not prune stale journal entries: %v\n", err)
		}
	}

	targetReleases, sourceReleases := p.targetReleases, p.sourceReleases
	byTag := make(map[string]release, len(targetReleases))
	for _, r := range targetReleases {
		byTag[r.TagName] = r
	}

	for _, src := range sourceReleases {
		fmt.Fprintf(os.Stderr, "  Release %s...\n", src.TagName)
		dst, exists := byTag[src.TagName]
		payload := map[string]any{
			"tag_name": src.TagName, "target_commitish": src.TargetCommitish,
			"name": src.Name, "body": src.Body, "draft": src.Draft, "prerelease": src.Prerelease,
			"make_latest": "false",
		}
		if exists {
			if err := r.call(r.target, "PATCH", fmt.Sprintf("repos/%s/releases/%d", target, dst.ID), jsonBody(payload), &dst); err != nil {
				return fmt.Errorf("update release %s: %w", src.TagName, err)
			}
		} else {
			if err := r.call(r.target, "POST", "repos/"+target+"/releases", jsonBody(payload), &dst); err != nil {
				return fmt.Errorf("create release %s: %w", src.TagName, err)
			}
		}
		if err := r.syncAssets(target, src, dst); err != nil {
			return err
		}
		byTag[src.TagName] = dst
	}
	// Set Latest only after every release and asset was successfully reconciled.
	if p.latest != "" {
		dst, ok := byTag[p.latest]
		if !ok {
			return fmt.Errorf("source Latest %q is absent from release snapshot; rerun", p.latest)
		}
		if r.dryRun {
			fmt.Fprintf(os.Stderr, "  Would set Latest to release %s after reconciliation\n", p.latest)
		} else if err := r.call(r.target, "PATCH", fmt.Sprintf("repos/%s/releases/%d", target, dst.ID), jsonBody(map[string]string{"make_latest": "true"}), nil); err != nil {
			return fmt.Errorf("set Latest: %w", err)
		}
	}
	return nil
}

const stagedSuffix = ".gh-replicate-"

// boundedStaging replaces the source name when the suffix would not fit; its
// fixed length keeps every candidate within maxAssetName.
const boundedStaging = "gh-replicate-"

// maxAssetName is conservative: GitHub rejects overlong asset names without
// documenting the exact limit, and a rejected staging name would repeat.
const maxAssetName = 255

// stagedAssetName is random, never derived from content or a canonical name
// alone: ownership comes from the journal entry written before the upload.
func stagedAssetName(name string, existing map[string]asset) (string, error) {
	// A legal name of up to maxAssetName bytes must still replicate: when the
	// suffix would not fit, stage under the bounded name instead. The rename
	// later publishes the original name either way.
	bounded := len(name)+len(stagedSuffix)+hex.EncodedLen(4) > maxAssetName
	for i := 0; i < 8; i++ {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generate staging name: %w", err)
		}
		h := hex.EncodeToString(b[:])
		candidate := name + stagedSuffix + h
		if bounded {
			candidate = boundedStaging + h
		}
		// A free name before the upload is part of the ownership proof: a
		// conflict on a name that was already taken is not our asset.
		if _, taken := existing[candidate]; !taken {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("asset %s: no free staging name after 8 attempts", name)
}

// errStagedMismatch proves the staged bytes differ from the freshly downloaded
// source. Any other verifyStaged failure is ambiguous — a read error or
// missing data — and never justifies deleting anything.
var errStagedMismatch = errors.New("staged copy does not match the source")

// boundedStagedNameRE matches the fixed-length staging name used when the
// suffix would not fit in maxAssetName.
var boundedStagedNameRE = regexp.MustCompile(`\Agh-replicate-[0-9a-f]{8}\z`)

// looksStaged reports whether a destination asset name has the shape of a
// staging copy this tool creates.
func looksStaged(name string) bool {
	return strings.Contains(name, stagedSuffix) || boundedStagedNameRE.MatchString(name)
}

func (r *replicator) syncAssets(target string, src, dst release) error {
	existing := make(map[string]asset, len(dst.Assets))
	known := make(map[int64]bool, len(dst.Assets))
	for _, a := range dst.Assets {
		existing[a.Name] = a
		known[a.ID] = true
	}

	journal := r.journal
	owned := false
	defer func() {
		if owned {
			journal.Close() // #nosec G104 -- deferred release of the journal lock at function exit; the closing error is not actionable and loses no journal data, which save() already synced
		}
	}()
	// syncReleases passes its already-open journal so the same lock file is
	// never locked twice in one process; direct callers open it here.
	ensureJournal := func() error {
		if journal != nil {
			return nil
		}
		j, err := openJournal(r.cacheDir, r.targetID, target, strings.ToLower(target))
		if err != nil {
			return err
		}
		journal, owned = j, true
		return nil
	}

	refreshed := false
	for _, a := range src.Assets {
		if !r.dryRun {
			if err := ensureJournal(); err != nil {
				return err
			}
		}
		// The preflight snapshot may be stale: the first asset that it says
		// needs work triggers one re-read of the release's assets, after which
		// every decision uses the fresh data. An unchanged release never re-reads.
		if !r.dryRun && !refreshed {
			if cur, ok := existing[a.Name]; !(ok && sameAsset(a, cur)) {
				fresh, err := r.listAssets(target, dst.ID)
				if err != nil {
					if isNotFound(err) {
						return errors.New("release changed during replication; rerun")
					}
					return fmt.Errorf("re-read assets of release %d: %w", dst.ID, err)
				}
				existing = make(map[string]asset, len(fresh))
				known = make(map[int64]bool, len(fresh))
				for _, fa := range fresh {
					existing[fa.Name] = fa
					known[fa.ID] = true
				}
				refreshed = true
				// A staged-looking leftover the journal does not claim is not
				// provably ours: report it once and never touch it.
				for _, fa := range fresh {
					if looksStaged(fa.Name) && !journal.provenStaged(fa.Name) {
						fmt.Fprintf(os.Stderr, "    Warning: staged-looking asset %q has no journal entry; leaving it untouched.\n", fa.Name)
					}
				}
			}
		}
		current, exists := existing[a.Name]
		if exists && sameAsset(a, current) {
			fmt.Fprintf(os.Stderr, "    Asset %s unchanged.\n", a.Name)
			if !r.dryRun {
				r.retireStaged(target, dst.ID, a.Name, existing, journal)
			}
			continue
		}
		if r.dryRun {
			fmt.Fprintf(os.Stderr, "    Would stage asset %s, delete the current copy and rename it.\n", a.Name)
			continue
		}
		fmt.Fprintf(os.Stderr, "    Replicating asset %s...\n", a.Name)
		if err := func() error {
			tmp, err := os.CreateTemp("", "gh-replicate-asset-*")
			if err != nil {
				return fmt.Errorf("create temporary asset file: %w", err)
			}
			defer os.Remove(tmp.Name())
			defer tmp.Close()

			if err := r.downloadAsset(r.source, a.URL, tmp); err != nil {
				return fmt.Errorf("download asset %s: %w", a.Name, err)
			}
			digest, err := verifyAsset(tmp, a)
			if err != nil {
				return err
			}
			if exists {
				equal, err := r.sameContent(a, current, digest)
				if err != nil {
					return fmt.Errorf("compare asset %s: %w", a.Name, err)
				}
				if equal {
					fmt.Fprintf(os.Stderr, "    Asset %s unchanged.\n", a.Name)
					return nil
				}
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("rewind asset %s: %w", a.Name, err)
			}

			// Stage the new bytes, verify them, then delete the previous asset and
			// rename the staged one into place. GitHub has no atomic swap; this
			// order never removes the only copy before a verified replacement exists.
			var staged asset
			hasStaged := false
			if entry, ok := journal.get(dst.ID, a.Name); ok {
				if cand, found := existing[entry.Staged]; found {
					staged, hasStaged = cand, true
				} else {
					fmt.Fprintf(os.Stderr, "    Journal entry %q is stale; staging again.\n", entry.Staged)
					if err := journal.del(dst.ID, a.Name); err != nil {
						return err
					}
				}
			}
			if hasStaged {
				// Only proof deletes. A staged copy whose freshly fetched digest
				// provably differs from the source is ours and obsolete, so it is
				// replaced; anything else is ambiguous, so the asset is aborted
				// with its journal entry — the only ownership proof — in place.
				if err := r.verifyStaged(target, staged, digest); err != nil {
					if !errors.Is(err, errStagedMismatch) {
						return fmt.Errorf("asset %s: staged copy %q could not be verified against the source (%w); it and its journal entry were left in place", a.Name, staged.Name, err)
					}
					fmt.Fprintf(os.Stderr, "    Staged asset %q has bytes that differ from the source; replacing it.\n", staged.Name)
					if err := r.deleteAsset(target, staged); err != nil {
						return fmt.Errorf("asset %s: the stale staged copy %q could not be removed; the journal still records it: %w", a.Name, staged.Name, err)
					}
					if err := journal.del(dst.ID, a.Name); err != nil {
						fmt.Fprintf(os.Stderr, "Warning: staged asset %s was removed but its journal entry could not be cleared: %v\n", staged.Name, err)
					}
					hasStaged = false
				}
			}
			if !hasStaged {
				name, err := stagedAssetName(a.Name, existing)
				if err != nil {
					return err
				}
				if len(name) > maxAssetName {
					return fmt.Errorf("asset %s: staging name is %d characters, over the %d limit", a.Name, len(name), maxAssetName)
				}
				if err := journal.set(dst.ID, a.Name, journalEntry{Staged: name}); err != nil {
					return err
				}
				uploaded, err := r.uploadAsset(target, dst.ID, name, a.Name, tmp, digest)
				if err != nil {
					found, ok, findErr := r.findAsset(target, dst.ID, name)
					if findErr != nil || !ok || known[found.ID] {
						return fmt.Errorf("stage asset %s as %q: %w (the upload outcome is unknown; a rerun reads the release before writing again)", a.Name, name, err)
					}
					// The fresh listing did not contain this asset, but a foreign
					// upload could have raced onto our random staged name. Adopt
					// only bytes the source proves; otherwise the journal entry
					// would authorise the next run to delete the foreign asset.
					// A 2xx response that describes this upload (ID set, matching
					// name) proves the asset is ours even when its size or digest
					// check failed, so an interrupted starter still stays
					// journal-proven for the rerun to replace.
					if uploaded.ID == 0 || uploaded.Name != name {
						if verErr := r.verifyStaged(target, found, digest); verErr != nil {
							if delErr := journal.del(dst.ID, a.Name); delErr != nil {
								return fmt.Errorf("stage asset %s as %q: the name is occupied by different bytes and nothing was deleted, and the journal entry could not be cleared either (%v; verify: %v; upload: %w)", a.Name, name, delErr, verErr, err)
							}
							return fmt.Errorf("stage asset %s as %q: the name is occupied by different bytes and nothing was deleted (verify: %v; upload: %w)", a.Name, name, verErr, err)
						}
					}
					fmt.Fprintf(os.Stderr, "    Asset %s reached %q despite the upload error.\n", a.Name, name)
					uploaded = found
				}
				staged, hasStaged = uploaded, true
				existing[name] = staged
			}
			if err := r.verifyStaged(target, staged, digest); err != nil {
				return err
			}
			if exists {
				if err := r.deleteAsset(target, current); err != nil {
					return fmt.Errorf("asset %s is staged as %q with verified bytes; removing the previous copy failed and it may or may not still exist: %w", a.Name, staged.Name, err)
				}
			}
			if err := r.renameAsset(target, staged, a.Name); err != nil {
				return fmt.Errorf("asset %s is staged as %q with verified bytes; the rename failed and may have been applied: %w (a rerun reads the release first)", a.Name, staged.Name, err)
			}
			if err := journal.del(dst.ID, a.Name); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: asset %s was replaced but its journal entry could not be cleared: %v\n", a.Name, err)
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
}

// retireStaged collects a staged copy that the journal proves is ours once the
// canonical asset carries the right bytes: there is nothing left for it to
// protect, so it is removed and its entry cleared. Failures are warnings — the
// entry stays (deleting it would orphan the asset) and the next run retries.
// Ownership is the journal entry plus the staged-name shape only, so a foreign
// asset that exactly re-occupied the random staged name would be collected too:
// shortcut: 4 random bytes in the staged name; upgrade to a longer nonce if
// re-occupation becomes plausible.
func (r *replicator) retireStaged(target string, releaseID int64, name string, existing map[string]asset, journal *assetJournal) {
	entry, ok := journal.get(releaseID, name)
	if !ok {
		return
	}
	if staged, found := existing[entry.Staged]; found {
		if err := r.deleteAsset(target, staged); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: staged asset %q for %s is no longer needed but could not be removed: %v\n", staged.Name, name, err)
			return
		}
		fmt.Fprintf(os.Stderr, "    Removed staged asset %q; the canonical copy is current.\n", staged.Name)
	}
	if err := journal.del(releaseID, name); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: staged asset %q for %s was collected but its journal entry could not be cleared: %v\n", entry.Staged, name, err)
	}
}

// verifyStaged proves the staged bytes are the ones we meant to publish before
// anything is deleted. Upload responses may omit the digest, so fall back to
// downloading the asset. A digest that provably differs from the source is
// wrapped in errStagedMismatch; every other failure is ambiguous.
func (r *replicator) verifyStaged(target string, a asset, digest string) error {
	if a.Digest != "" {
		if a.Digest != digest {
			return fmt.Errorf("%w: staged asset %q has digest %s, want %s; the previous copy is kept", errStagedMismatch, a.Name, a.Digest, digest)
		}
		return nil
	}
	if a.URL == "" {
		return fmt.Errorf("staged asset %q has no digest or URL; the previous copy is kept", a.Name)
	}
	hash := sha256.New()
	if err := r.downloadAsset(r.target, a.URL, hash); err != nil {
		return fmt.Errorf("verify staged asset %q: %w", a.Name, err)
	}
	if got := fmt.Sprintf("sha256:%x", hash.Sum(nil)); got != digest {
		return fmt.Errorf("%w: staged asset %q has digest %s, want %s; the previous copy is kept", errStagedMismatch, a.Name, got, digest)
	}
	return nil
}

func (r *replicator) renameAsset(target string, a asset, name string) error {
	return r.call(r.target, "PATCH", fmt.Sprintf("repos/%s/releases/assets/%d", target, a.ID), jsonBody(map[string]string{"name": name}), nil)
}

func (r *replicator) deleteAsset(target string, a asset) error {
	return r.call(r.target, "DELETE", fmt.Sprintf("repos/%s/releases/assets/%d", target, a.ID), nil, nil)
}

// listAssets reads a release's current assets. syncAssets re-reads it once
// when the preflight snapshot says a write is needed.
func (r *replicator) listAssets(target string, releaseID int64) ([]asset, error) {
	return getAll[asset](r, r.target, fmt.Sprintf("repos/%s/releases/%d/assets?per_page=100", target, releaseID))
}

// findAsset reads the release again to reconcile an upload whose outcome the
// response did not settle.
func (r *replicator) findAsset(target string, releaseID int64, name string) (asset, bool, error) {
	assets, err := r.listAssets(target, releaseID)
	if err != nil {
		return asset{}, false, err
	}
	for _, a := range assets {
		if a.Name == name {
			return a, true, nil
		}
	}
	return asset{}, false, nil
}

// sameContent hashes the destination only when its digest cannot decide.
func (r *replicator) sameContent(a, d asset, digest string) (bool, error) {
	if strings.HasPrefix(d.Digest, "sha256:") {
		return d.Digest == digest, nil
	}
	if d.Size != a.Size {
		return false, nil
	}
	if d.URL == "" {
		return false, errors.New("destination asset URL is missing")
	}
	hash := sha256.New()
	if err := r.downloadAsset(r.target, d.URL, hash); err != nil {
		return false, err
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)) == digest, nil
}

func (r *replicator) downloadAsset(s side, path string, dst io.Writer) error {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("asset request failed: HTTP %d", resp.StatusCode)
	}
	_, err = io.Copy(dst, resp.Body)
	return err
}

func (r *replicator) uploadAsset(target string, releaseID int64, name, mediaName string, src *os.File, digest string) (asset, error) {
	stat, err := src.Stat()
	if err != nil {
		return asset{}, err
	}

	contentType := mime.TypeByExtension(filepath.Ext(mediaName))
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	path := fmt.Sprintf("https://uploads.github.com/repos/%s/releases/%d/assets?name=%s", target, releaseID, url.QueryEscape(name))
	req, err := http.NewRequestWithContext(r.ctx, http.MethodPost, path, io.LimitReader(src, stat.Size()))
	if err != nil {
		return asset{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = stat.Size()

	resp, err := r.target.httpClient.Do(req)
	if err != nil {
		return asset{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return asset{}, fmt.Errorf("read asset response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(body) > 4096 {
			body = body[:4096]
		}
		return asset{}, fmt.Errorf("asset request failed: HTTP %d: %q", resp.StatusCode, body)
	}
	var uploaded asset
	if err := json.Unmarshal(body, &uploaded); err != nil {
		return asset{}, fmt.Errorf("decode asset response: %w (body %q)", err, body)
	}
	if uploaded.Size != stat.Size() {
		return uploaded, fmt.Errorf("asset %s: uploaded size %d, expected %d", name, uploaded.Size, stat.Size())
	}
	if strings.HasPrefix(uploaded.Digest, "sha256:") && uploaded.Digest != digest {
		return uploaded, fmt.Errorf("asset %s: uploaded SHA-256 differs from source", name)
	}
	return uploaded, nil
}

func sameAsset(a, b asset) bool {
	if a.Digest != "" && b.Digest != "" {
		return a.Digest == b.Digest
	}
	return false
}

func getAll[T any](r *replicator, s side, path string) ([]T, error) {
	var all []T
	for {
		resp, err := s.client.RequestWithContext(r.ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		var page []T
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close() // #nosec G104 -- HTTP response body closed after decode on every path; the decode error is checked next and a close error loses no data
		if err != nil {
			return nil, err
		}
		all = append(all, page...)

		match := nextLink.FindStringSubmatch(resp.Header.Get("Link"))
		if len(match) == 0 {
			return all, nil
		}
		next := match[1]
		u, err := url.Parse(next)
		if err != nil {
			return nil, fmt.Errorf("pagination next link %q: %w", next, err)
		}
		// Relative paths stay on the current host; an absolute (or
		// protocol-relative) URL must still be GitHub or the authenticated
		// GET would be issued to a host we never intended to call.
		if u.IsAbs() || u.Host != "" {
			if u.Scheme != "https" || (u.Host != "github.com" && u.Host != "api.github.com") {
				return nil, fmt.Errorf("%w: %q (scheme %q, host %q)", errOffHostLink, next, u.Scheme, u.Host)
			}
		}
		path = next
	}
}

func jsonBody(v any) io.Reader {
	var b bytes.Buffer
	_ = json.NewEncoder(&b).Encode(v)
	return &b
}

// Validate downloaded bytes before deleting an existing destination asset.
func verifyAsset(file *os.File, a asset) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() != a.Size {
		return "", fmt.Errorf("asset %s: downloaded size differs from source", a.Name)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	digest := fmt.Sprintf("sha256:%x", hash.Sum(nil))
	if strings.HasPrefix(a.Digest, "sha256:") && digest != a.Digest {
		return "", fmt.Errorf("asset %s: downloaded SHA-256 differs from source", a.Name)
	}
	return digest, nil
}
