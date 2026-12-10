// Package prstack manages a stack of GitHub pull requests with one commit
// per PR. By default, [Load] requires a valid, unique Change-Id trailer on
// every commit and matches PRs only by Change-Id identity.
//
// A stack is the set of commits between the upstream base and your working
// branch's head.  Each commit gets its own branch and PR, chained base-to-head.
// Set [Options.Identity] to [IdentityMatching] to opt into reconciliation
// without requiring Change-Ids. This mode uses manifests embedded as hidden
// HTML comments in PR bodies and applies these matching rules:
//
//  1. manifest change-id  (exact — used when the commit has a Change-Id trailer)
//  2. manifest patch-id   (exact — survives clean rebase and reorder)
//  3. legacy branch name  (exact — adopts pre-manifest stacks)
//  4. commit history     (exact SHA or recorded local amend)
//  5. singleton stack    (one commit and one open PR on the same stack base)
//  6. title + author     (heuristic; flagged for review)
//
// Commit messages are never modified.  Existing stacks built with
// Change-Id-derived branch names keep working (rule 3), and one Sync call
// seeds manifests onto every PR for subsequent matching.
//
// In matching mode, a one-commit stack reuses its sole open PR on the stack
// base, even when both the title and patch have changed. Amend history for
// larger stacks comes from the current worktree's HEAD reflog. If matching
// remains unresolved, Sync stops before creating PRs alongside unmatched
// open PRs. Use [Stack.Link] to resolve those mappings explicitly.
//
// Typical use:
//
//	stack, err := prstack.Load(prstack.Options{Dir: "/path/to/repo", Prefix: "raggi/foo"})
//	if err != nil {
//		return err
//	}
//	report, err := stack.Sync(prstack.SyncOptions{})
//
// Commands run git and gh in [Options.Dir]. Load captures the absolute
// directory, so later Stack operations use the same repository without
// changing the process working directory.
package prstack

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ── options ───────────────────────────────────────────────────────────────────

// Options configures stack resolution. Repository settings fall back to
// git config (prstack.*) and then to defaults as documented on each field.
type Options struct {
	// Dir is the directory in which git and gh commands run. Empty uses the
	// current working directory. Load captures an absolute path for all
	// subsequent Stack operations. This option is not read from git config.
	Dir string
	// Identity selects commit-to-PR reconciliation. The default,
	// IdentityChangeID, requires Change-Id trailers and uses no patch or
	// title heuristics. IdentityMatching explicitly enables matching without
	// Change-Ids. This option is not read from git config.
	Identity IdentityMode
	// Base is the upstream base branch. Empty: `prstack.base`, then the
	// remote default branch (`refs/remotes/<remote>/HEAD`, or a bare
	// common repository's `HEAD`), then "main".
	Base string
	// Remote is the git remote to push to.  Empty: `prstack.remote`,
	// then "origin" if present, else the first remote.
	Remote string
	// Prefix is the working branch / stack prefix.  Empty: `prstack.prefix`,
	// then the current branch.
	Prefix string
	// Draft controls whether new PRs are created as drafts.  Nil:
	// `prstack.draft`, then true.
	Draft *bool
	// StripChangeID controls whether Sync rewrites pushed commits in Git's
	// object store to remove Change-Id trailers without modifying the local
	// branch or working tree. Nil: `prstack.push.strip-commit-id`, then false.
	StripChangeID *bool
	// GitHubStack controls whether Sync maintains unmerged stack PRs in a
	// native GitHub pull request stack via the GitHub Stacks REST API. When
	// false, Sync removes any existing GitHub stack containing the stack's
	// PRs and does not create or extend one. Nil: `prstack.github-stack`,
	// then true.
	GitHubStack *bool
}

// resolveStr resolves a flag/config/default string option.
func (runner commandRunner) resolveStr(flagVal, configKey string, def func() (string, error)) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if v := runner.gitConfig(configKey); v != "" {
		return v, nil
	}
	if def != nil {
		return def()
	}
	return "", nil
}

func (runner commandRunner) resolveBool(flagVal *bool, configKey string, def bool) bool {
	if flagVal != nil {
		return *flagVal
	}
	if v := strings.ToLower(strings.TrimSpace(runner.gitConfig(configKey))); v != "" {
		switch v {
		case "false", "0", "no", "off":
			return false
		case "true", "1", "yes", "on":
			return true
		default:
			return def
		}
	}
	return def
}

func (runner commandRunner) resolveDraft(flagVal *bool) bool {
	return runner.resolveBool(flagVal, "draft", true)
}

func (runner commandRunner) resolveStripChangeID(flagVal *bool) bool {
	return runner.resolveBool(flagVal, "push.strip-commit-id", false)
}

func (runner commandRunner) resolveGitHubStack(flagVal *bool) bool {
	return runner.resolveBool(flagVal, "github-stack", true)
}

// ── data types ────────────────────────────────────────────────────────────────

// PR state values as used in StackEntry.PR.State and Orphan.PR.State.
const (
	PRStateOpen   = "OPEN"
	PRStateDraft  = "DRAFT"
	PRStateMerged = "MERGED"
	PRStateClosed = "CLOSED"
)

// Commit represents a single commit in the stack.
type Commit struct {
	SHA      string
	Title    string // first line of the commit message
	Body     string // everything after the first blank line
	Author   string // "Name <email>"
	ChangeID string // full "I<40hex>" value, or "" if absent
	PatchID  string // stable hash of the commit diff, or "" if unset
}

// PRInfo describes a PR as recorded on GitHub.
type PRInfo struct {
	Number int
	URL    string
	State  string // OPEN, DRAFT, MERGED, CLOSED
	Title  string
	Base   string // base branch as currently recorded on GitHub
	// Manifest is the prstack manifest parsed from the PR body, if any.
	Manifest *Manifest
}

// StackEntry is one slot in the stack — one commit, one branch, one PR.
type StackEntry struct {
	Idx         int // 1-indexed (1 = oldest, closest to base)
	Commit      Commit
	Branch      string // branch for this commit
	BaseBranch  string // PR target on GitHub (previous entry's branch, or the stack base)
	PR          PRInfo // zero value if no PR
	MatchReason string // change-id | patch-id | branch-name | history | stack | title | new
	Flagged     bool   // heuristic match — verify before trusting
}

// MatchReason values reported in StackEntry.MatchReason.
const (
	MatchChangeID  = "change-id"   // exact: manifest change-id == commit Change-Id trailer
	MatchPatchID   = "patch-id"    // exact: manifest patch-id == commit patch-id
	MatchBranchNam = "branch-name" // exact: legacy Change-Id/SHA-derived branch name
	MatchHistory   = "history"     // commit SHA or local amend history
	MatchStack     = "stack"       // sole commit and sole open PR on the stack base
	MatchTitle     = "title"       // heuristic: title (+author); catches amends
	MatchNew       = "new"         // no match; Sync mints a fresh branch + PR
)

// Orphan is a stack branch/PR whose commit no longer exists in the stack
// (squash-merged, dropped, or superseded by a rewritten commit).
type Orphan struct {
	Branch string
	PR     PRInfo
}

// Stack is the reconciled state of one working branch. It retains the
// directory and identity mode selected by [Load].
type Stack struct {
	Prefix        string // working-branch prefix
	Base          string // upstream base branch
	Remote        string // git remote
	Draft         bool   // whether Sync creates new PRs as drafts
	StripChangeID bool   // whether Sync strips Change-Id trailers from pushed commits
	GitHubStack   bool   // whether Sync maintains a native GitHub pull request stack
	Entries       []StackEntry
	Orphans       []Orphan
	repo          string
	forkSHA       string
	identity      IdentityMode
	commands      commandRunner
}

// Repository returns the resolved GitHub repository identifier (host/owner/repo).
func (s *Stack) Repository() string {
	return s.repo
}

// Entry returns stack entry n (1-indexed, oldest first).
func (s *Stack) Entry(n int) (*StackEntry, error) {
	if n < 1 || n > len(s.Entries) {
		return nil, fmt.Errorf("index %d out of range (stack has %d entries)", n, len(s.Entries))
	}
	return &s.Entries[n-1], nil
}

// ── loading ───────────────────────────────────────────────────────────────────

// Load resolves options against git config and repository state, then
// reconciles the local commits against the stack's existing PRs.  It hits
// the network once (one `gh pr list`) plus a `git fetch` of the base branch.
//
// Options.Dir must identify a git working tree checked out to a non-base branch.
// The default identity mode rejects missing, invalid, or duplicate Change-Ids
// before querying PRs. Identity errors wrap [ErrMissingChangeID],
// [ErrInvalidChangeID], or [ErrDuplicateChangeID].
func Load(opts Options) (*Stack, error) {
	if err := opts.Identity.validate(); err != nil {
		return nil, err
	}
	runner, err := newCommandRunner(opts.Dir)
	if err != nil {
		return nil, err
	}
	branch, err := runner.currentBranch()
	if err != nil {
		return nil, err
	}
	if isBaseBranch(branch) {
		return nil, fmt.Errorf("on branch %q — checkout a feature branch first", branch)
	}

	remote, err := runner.resolveStr(opts.Remote, "remote", runner.detectRemote)
	if err != nil {
		return nil, err
	}
	base, err := runner.resolveStr(opts.Base, "base", func() (string, error) {
		return runner.detectBase(remote)
	})
	if err != nil {
		return nil, err
	}
	if branch == base {
		return nil, fmt.Errorf("on branch %q — checkout a feature branch first", branch)
	}
	prefix, err := runner.resolveStr(opts.Prefix, "prefix", func() (string, error) { return branch, nil })
	if err != nil {
		return nil, err
	}

	repo, err := runner.githubRepo(remote)
	if err != nil {
		return nil, err
	}

	fork, err := runner.findForkSHA(remote, base)
	if err != nil {
		return nil, err
	}
	commits, err := runner.commitsSince(fork)
	if err != nil {
		return nil, err
	}

	stack, err := runner.buildStack(commits, prefix, base, repo, opts.Identity)
	if err != nil {
		return nil, err
	}
	stack.Remote = remote
	stack.Draft = runner.resolveDraft(opts.Draft)
	stack.StripChangeID = runner.resolveStripChangeID(opts.StripChangeID)
	stack.GitHubStack = runner.resolveGitHubStack(opts.GitHubStack)
	stack.forkSHA = fork
	return stack, nil
}

func isBaseBranch(branch string) bool {
	switch branch {
	case "HEAD", "main", "master", "trunk":
		return true
	}
	return false
}

// ── git helpers ───────────────────────────────────────────────────────────────

func (runner commandRunner) currentBranch() (string, error) {
	out, err := runner.gitOutErr("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", fmt.Errorf("not a git repository: %w", err)
	}
	return out, nil
}

func (runner commandRunner) detectRemote() (string, error) {
	out, err := runner.gitOutErr("remote")
	if err != nil {
		return "", err
	}
	for _, r := range strings.Split(out, "\n") {
		if r == "origin" {
			return "origin", nil
		}
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 0 && lines[0] != "" {
		return lines[0], nil
	}
	return "", fmt.Errorf("no git remotes configured")
}

func (runner commandRunner) detectBase(remote string) (string, error) {
	if remote != "" {
		if r := runner.git("symbolic-ref", "-q", "refs/remotes/"+remote+"/HEAD"); r.Code == 0 {
			if branch, ok := strings.CutPrefix(strings.TrimSpace(r.Stdout), "refs/remotes/"+remote+"/"); ok && branch != "" {
				return branch, nil
			}
		}
	}
	if r := runner.git("rev-parse", "--git-common-dir"); r.Code == 0 {
		if common := strings.TrimSpace(r.Stdout); common != "" {
			if bare := runner.git("--git-dir="+common, "rev-parse", "--is-bare-repository"); bare.Code == 0 && strings.TrimSpace(bare.Stdout) == "true" {
				if head := runner.git("--git-dir="+common, "symbolic-ref", "-q", "HEAD"); head.Code == 0 {
					if branch, ok := strings.CutPrefix(strings.TrimSpace(head.Stdout), "refs/heads/"); ok && branch != "" {
						if runner.remoteBranchExists(remote, branch) || runner.localBranchExists(branch) {
							return branch, nil
						}
					}
				}
			}
		}
	}
	return "main", nil
}

func (runner commandRunner) findForkSHA(remote, base string) (string, error) {
	// Fetch quietly so we have an up-to-date remote tracking ref.
	runner.git("fetch", remote, base, "--quiet")
	ref := remote + "/" + base
	r := runner.git("merge-base", "HEAD", ref)
	if r.Code != 0 {
		// Fallback: try without remote prefix (local branch exists).
		r = runner.git("merge-base", "HEAD", base)
	}
	if r.Code != 0 {
		return "", fmt.Errorf("cannot find merge-base between HEAD and %s/%s", remote, base)
	}
	return r.Stdout, nil
}

var changeIDRe = regexp.MustCompile(`(?im)^Change-Id:\s*(I[0-9a-f]{40})\s*$`)

func extractChangeID(msg string) string {
	m := changeIDRe.FindStringSubmatch(msg)
	if m != nil {
		return m[1]
	}
	return ""
}

// patchIDOf returns the stable patch-id of a commit's diff — the hash git
// itself uses to recognize "the same change" across rebases.  It is stable
// under reorder and clean rebase, but changes when the commit is amended
// or conflicts are resolved against a moved base.
func (runner commandRunner) patchIDOf(sha string) string {
	d := runner.runCmd("", "git", "diff-tree", "-p", sha)
	if d.Code != 0 || strings.TrimSpace(d.Stdout) == "" {
		return ""
	}
	r := runner.runCmd(d.Stdout, "git", "patch-id", "--stable")
	if r.Code != 0 {
		return ""
	}
	f := strings.Fields(r.Stdout)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

func (runner commandRunner) commitsSince(forkSHA string) ([]Commit, error) {
	log, err := runner.gitOutErr("log", "--format=%H%x1f%an%x1f%ae%x1f%B%x1e", forkSHA+"..HEAD")
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	if log == "" {
		return nil, nil
	}
	commits := []Commit{}
	for _, rec := range strings.Split(log, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 4)
		if len(parts) != 4 {
			continue
		}
		sha, name, email, msg := parts[0], parts[1], parts[2], parts[3]
		lines := strings.SplitN(msg, "\n", 2)
		title := lines[0]
		body := ""
		if len(lines) == 2 {
			body = strings.TrimSpace(lines[1])
		}
		commits = append(commits, Commit{
			SHA:      sha,
			Title:    title,
			Body:     body,
			Author:   fmt.Sprintf("%s <%s>", name, email),
			ChangeID: extractChangeID(msg),
			PatchID:  runner.patchIDOf(sha),
		})
	}
	// reverse so index 0 is oldest (closest to base)
	for i, j := 0, len(commits)-1; i < j; i, j = i+1, j-1 {
		commits[i], commits[j] = commits[j], commits[i]
	}
	return commits, nil
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func (runner commandRunner) localBranchExists(name string) bool {
	r := runner.git("show-ref", "--verify", "refs/heads/"+name)
	return r.Code == 0
}

func (runner commandRunner) remoteBranchExists(remote, name string) bool {
	r := runner.git("show-ref", "--verify", "refs/remotes/"+remote+"/"+name)
	return r.Code == 0
}

// ── branch naming ─────────────────────────────────────────────────────────────

// branchName mints a stack branch name for a brand-new commit: the working
// branch prefix plus 8 hex chars of the Change-Id if present, else the short
// SHA.  Once a commit has been matched to a PR, the PR's existing branch
// name is used instead (see reconcile).
func branchName(prefix string, c Commit) string {
	if c.ChangeID != "" {
		// ChangeID is "I<40hex>" — skip the leading 'I', take 8 chars.
		return prefix + "-" + c.ChangeID[1:9]
	}
	return prefix + "-" + shortSHA(c.SHA)
}

// ── git config ────────────────────────────────────────────────────────────────

func (runner commandRunner) gitConfig(key string) string {
	r := runner.git("config", "--get", "prstack."+key)
	if r.Code != 0 {
		return ""
	}
	return strings.TrimSpace(r.Stdout)
}

// ── PR lookup ─────────────────────────────────────────────────────────────────

// ListPRs returns every PR (any state) whose head branch belongs to the
// stack with the given prefix, with its manifest parsed if present.  This
// is the remote half of the stack state; combine with local commits via
// Load for full reconciliation. ListPRs uses the current working directory;
// use [ListPRsIn] to select a different directory.
func ListPRs(prefix string) ([]PRInfo, error) {
	return ListPRsIn("", prefix)
}

// ListPRsIn lists the stack PRs in dir using that repository's remote
// configuration. Empty dir uses the current working directory.
func ListPRsIn(dir, prefix string) ([]PRInfo, error) {
	runner, err := newCommandRunner(dir)
	if err != nil {
		return nil, err
	}
	repo, err := (&Stack{commands: runner}).repository()
	if err != nil {
		return nil, err
	}
	prs, err := runner.collectPRs(prefix, repo)
	if err != nil {
		return nil, err
	}
	out := make([]PRInfo, 0, len(prs))
	for _, br := range sortedBranches(prs) {
		rec := prs[br]
		info := prInfoFromJSON(rec.PR)
		info.Manifest = rec.Man
		out = append(out, info)
	}
	return out, nil
}

func sortedBranches(prs map[string]prRecord) []string {
	keys := make([]string, 0, len(prs))
	for k := range prs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ── reconciliation ────────────────────────────────────────────────────────────

// buildStack reconciles local commits against the stack's existing PRs
// (one gh call) and chains each entry's base to the branch below it.
func (runner commandRunner) buildStack(commits []Commit, prefix, base, repo string, mode IdentityMode) (*Stack, error) {
	if err := validateCommitIdentities(commits, mode); err != nil {
		return nil, err
	}
	prs, err := runner.collectPRs(prefix, repo)
	if err != nil {
		return nil, err
	}
	var stack *Stack
	if mode == IdentityChangeID {
		stack, err = reconcileByChangeID(commits, prefix, base, prs)
		if err != nil {
			return nil, err
		}
	} else {
		stack = reconcile(commits, prefix, base, prs, runner.amendHistory())
	}
	stack.repo = repo
	stack.commands = runner
	return stack, nil
}

// reconcile applies each matching rule across the whole stack before trying
// weaker rules. A match must be unique in both directions. Unmatched commits
// receive new branch names, and unmatched PRs become orphans. Each rule
// prefers open PRs over closed or merged matches.
func reconcile(commits []Commit, prefix, base string, prs map[string]prRecord, history map[string][]string) *Stack {
	used := map[string]bool{}
	entries := make([]StackEntry, len(commits))
	prior := make(map[string][]string)
	for i, c := range commits {
		entries[i] = StackEntry{Idx: i + 1, Commit: c}
		prior[c.SHA] = priorCommits(c.SHA, history)
	}

	openPRs := 0
	for _, r := range prs {
		if r.PR.State == PRStateOpen || r.PR.State == PRStateDraft {
			openPRs++
		}
	}

	rules := []struct {
		reason string
		match  func(Commit, string, prRecord) bool
	}{
		{MatchChangeID, func(c Commit, _ string, r prRecord) bool {
			return c.ChangeID != "" && r.Man != nil && r.Man.ChangeID == c.ChangeID
		}},
		{MatchPatchID, func(c Commit, _ string, r prRecord) bool {
			return c.PatchID != "" && r.Man != nil && r.Man.PatchID == c.PatchID
		}},
		{MatchBranchNam, func(c Commit, br string, _ prRecord) bool {
			return br == branchName(prefix, c)
		}},
		{MatchHistory, func(c Commit, br string, r prRecord) bool {
			if c.SHA != "" && r.Man != nil && r.Man.CommitSHA == c.SHA {
				return true
			}
			for _, old := range prior[c.SHA] {
				if r.Man != nil && r.Man.CommitSHA != "" {
					if r.Man.CommitSHA == old {
						return true
					}
				} else if br == branchName(prefix, Commit{SHA: old}) {
					// Older manifests have no commit SHA. Their original
					// SHA-derived branch still identifies the first sync.
					return true
				}
			}
			return false
		}},
		{MatchStack, func(c Commit, br string, r prRecord) bool {
			if len(commits) != 1 || openPRs != 1 || r.PR.BaseRefName != base ||
				!strings.HasPrefix(br, prefix+"-") ||
				(r.PR.State != PRStateOpen && r.PR.State != PRStateDraft) {
				return false
			}
			if r.Man != nil {
				if r.Man.Stack != "" && r.Man.Stack != prefix {
					return false
				}
				if c.ChangeID != "" && r.Man.ChangeID != "" && c.ChangeID != r.Man.ChangeID {
					return false
				}
			}
			return true
		}},
		{MatchTitle, func(c Commit, _ string, r prRecord) bool {
			return r.Man != nil && r.Man.Title == c.Title &&
				(r.Man.Author == "" || r.Man.Author == c.Author)
		}},
	}
	branches := sortedBranches(prs)
	for _, rule := range rules {
		candidates := make([][]string, len(entries))
		counts := make(map[string]int)
		for i, e := range entries {
			if e.Branch != "" {
				continue
			}
			var active, inactive []string
			for _, br := range branches {
				if used[br] || !rule.match(e.Commit, br, prs[br]) {
					continue
				}
				state := prs[br].PR.State
				if state == PRStateOpen || state == PRStateDraft {
					active = append(active, br)
				} else {
					inactive = append(inactive, br)
				}
			}
			candidates[i] = active
			if len(active) == 0 {
				candidates[i] = inactive
			}
			for _, br := range candidates[i] {
				counts[br]++
			}
		}
		for i, choices := range candidates {
			if len(choices) != 1 || counts[choices[0]] != 1 {
				continue
			}
			br := choices[0]
			entries[i].Branch = br
			entries[i].MatchReason = rule.reason
			entries[i].Flagged = rule.reason == MatchTitle
			entries[i].PR = prInfoFromJSON(prs[br].PR)
			used[br] = true
		}
	}
	for i := range entries {
		if entries[i].Branch == "" {
			entries[i].Branch = branchName(prefix, entries[i].Commit)
			entries[i].MatchReason = MatchNew
		}
	}

	stack := stackFromEntries(entries, prefix, base, prs, used)
	stack.identity = IdentityMatching
	return stack
}

func stackFromEntries(entries []StackEntry, prefix, base string, prs map[string]prRecord, used map[string]bool) *Stack {
	// Chain each entry's PR base to the branch below it, skipping merged PRs
	// so unmerged entries above a merged commit target the upstream base rather
	// than a merged PR's branch.
	prevBase := base
	for i := range entries {
		entries[i].BaseBranch = prevBase
		if entries[i].PR.State != PRStateMerged {
			prevBase = entries[i].Branch
		}
	}

	// Orphans: PRs in this stack matched by no commit.
	orphans := []Orphan{}
	for _, br := range sortedBranches(prs) {
		if used[br] {
			continue
		}
		orphans = append(orphans, Orphan{Branch: br, PR: prInfoFromJSON(prs[br].PR)})
	}

	return &Stack{Prefix: prefix, Base: base, Entries: entries, Orphans: orphans}
}
