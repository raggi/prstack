// Package prstack manages a stack of GitHub pull requests with one commit
// per PR.
//
// A stack consists of the commits on a feature branch above an upstream base
// branch. Each commit maps to its own branch and PR, chained base-to-head.
//
// By default, [Load] uses [IdentityChangeID], which requires a valid, unique
// Change-Id trailer on every commit and matches PRs only by Change-Id
// identity. Set [Options.Identity] to [IdentityMatching] to reconcile commits
// without requiring Change-Id trailers. Matching mode stores a hidden
// [Manifest] comment in each PR body and applies these rules in order:
//
//  1. Manifest Change-Id matching the commit Change-Id trailer.
//  2. Manifest patch-id matching the commit patch-id across clean rebases and reorders.
//  3. Legacy Change-Id or SHA-derived branch name.
//  4. Exact commit SHA or local amend history from the worktree HEAD reflog.
//  5. Singleton stack with one local commit and one open PR on the stack base.
//  6. Commit title and author heuristic, marked with [StackEntry.Flagged].
//
// Local commit messages are never modified. In [IdentityMatching] mode,
// [Stack.Sync] refuses to create new PRs while unmatched open PRs remain in
// the stack; call [Stack.Link] to bind a commit to an existing PR explicitly.
//
// All git and gh commands run in [Options.Dir]. [Load] captures the absolute
// directory path so later [Stack] methods operate on the same repository
// without changing the process working directory.
package prstack

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ── options ───────────────────────────────────────────────────────────────────

// Options configures [Load]. Repository settings fall back to git config
// keys under prstack.* using standard git config precedence, and then to the
// defaults documented on each field.
type Options struct {
	// Dir is the working tree directory in which git and gh commands run.
	// An empty value uses the current working directory. Load captures the
	// resolved absolute path for all subsequent [Stack] operations. Dir is
	// not read from git config.
	Dir string

	// Identity selects how commits are reconciled with PRs. The default,
	// [IdentityChangeID], requires Change-Id trailers and uses no patch or
	// title heuristics. [IdentityMatching] enables reconciliation without
	// Change-Id trailers. Identity is not read from git config.
	Identity IdentityMode

	// Base is the upstream base branch. When empty, Load checks
	// prstack.base, then refs/remotes/<remote>/HEAD, then a bare common
	// repository's HEAD, and finally falls back to "main".
	Base string

	// Remote is the git remote to fetch from and push to. When empty, Load
	// checks prstack.remote, then uses "origin" if present, or otherwise
	// the first configured remote.
	Remote string

	// Prefix is the stack branch prefix. When empty, Load checks
	// prstack.prefix and then uses the current branch name.
	Prefix string

	// Draft reports whether [Stack.Sync] creates new PRs as drafts. When
	// nil, Load checks prstack.draft and defaults to true.
	Draft *bool

	// StripChangeID reports whether [Stack.Sync] strips Change-Id trailers
	// from pushed commits in Git's object store without modifying the local
	// branch or working tree. When nil, Load checks
	// prstack.push.strip-commit-id and defaults to false.
	StripChangeID *bool

	// GitHubStack reports whether [Stack.Sync] maintains unmerged stack PRs
	// in a native GitHub pull request stack via the GitHub Stacks REST API.
	// When false, Sync unstacks any existing GitHub stack containing the
	// stack's PRs and does not create or extend one. When nil, Load checks
	// prstack.github-stack and defaults to true.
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

// PR state values used in [PRInfo.State] and [EntryResult.PRState].
const (
	PRStateOpen   = "OPEN"
	PRStateDraft  = "DRAFT"
	PRStateMerged = "MERGED"
	PRStateClosed = "CLOSED"
)

// Commit represents a single local commit in a stack.
type Commit struct {
	SHA      string
	Title    string // first line of the commit message
	Body     string // trimmed commit message after the first newline, including trailers
	Author   string // "Name <email>"
	ChangeID string // full "I<40hex>" trailer value, or "" if absent
	PatchID  string // stable hash of the commit diff, or "" if empty or unavailable
}

// PRInfo describes a pull request as recorded on GitHub.
type PRInfo struct {
	Number int
	URL    string
	State  string // one of PRStateOpen, PRStateDraft, PRStateMerged, or PRStateClosed
	Title  string
	Base   string // base branch currently recorded on GitHub
	// Manifest is the prstack manifest parsed from the PR body, or nil if absent.
	Manifest *Manifest
}

// StackEntry pairs one local commit with its target branch, PR base branch,
// and matched pull request.
type StackEntry struct {
	Idx         int // 1-indexed position in the stack, oldest commit first
	Commit      Commit
	Branch      string // remote and local branch name for this commit
	BaseBranch  string // desired PR base branch on GitHub
	PR          PRInfo // zero value when no PR is matched
	MatchReason string // one of the Match* constants
	Flagged     bool   // true when matched by heuristic (MatchTitle)
}

// MatchReason values reported in [StackEntry.MatchReason] and
// [EntryResult.MatchReason].
const (
	MatchChangeID   = "change-id"   // manifest Change-Id matched the commit Change-Id trailer
	MatchPatchID    = "patch-id"    // manifest patch-id matched the commit patch-id
	MatchBranchName = "branch-name" // legacy Change-Id or SHA-derived branch name matched
	MatchHistory    = "history"     // exact commit SHA or local amend reflog history matched
	MatchStack      = "stack"       // sole commit matched the sole open PR on the stack base
	MatchTitle      = "title"       // heuristic match on commit title and author
	MatchManual     = "manual"      // bound explicitly by Stack.Link
	MatchNew        = "new"         // no existing PR matched; Sync creates a new branch and PR
)

// Orphan describes a stack PR whose commit is no longer present in the local
// branch.
type Orphan struct {
	Branch string
	PR     PRInfo
}

// Stack is the reconciled state of one working branch. It retains the
// directory and [IdentityMode] captured by [Load].
type Stack struct {
	Prefix        string // working branch stack prefix
	Base          string // upstream base branch
	Remote        string // git remote name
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

// Repository returns the resolved GitHub repository identifier in
// "host/owner/repo" form.
func (s *Stack) Repository() string {
	return s.repo
}

// Entry returns the 1-indexed stack entry n, where 1 is the oldest commit
// closest to the base branch. It returns an error if n is out of range.
func (s *Stack) Entry(n int) (*StackEntry, error) {
	if n < 1 || n > len(s.Entries) {
		return nil, fmt.Errorf("index %d out of range (stack has %d entries)", n, len(s.Entries))
	}
	return &s.Entries[n-1], nil
}

// ── loading ───────────────────────────────────────────────────────────────────

// Load resolves opts against git config and repository state, fetches the
// upstream base branch, queries existing stack PRs once via gh, and
// reconciles local commits against those PRs.
//
// Options.Dir must identify a git working tree checked out to a non-base
// branch (not detached HEAD, main, master, trunk, or the resolved Base). In
// [IdentityChangeID] mode, Load validates all local commits before querying
// GitHub and returns an error wrapping [ErrMissingChangeID],
// [ErrInvalidChangeID], or [ErrDuplicateChangeID] on failure.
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

// ListPRs returns every PR in any state whose head branch starts with
// prefix+"-", sorted by head branch name, with each PR's [Manifest] parsed
// if present. ListPRs runs in the current working directory; use [ListPRsIn]
// to query another repository directory.
func ListPRs(prefix string) ([]PRInfo, error) {
	return ListPRsIn("", prefix)
}

// ListPRsIn returns every PR in any state whose head branch starts with
// prefix+"-" in the repository at dir, sorted by head branch name. An empty
// dir uses the current working directory.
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
		{MatchBranchName, func(c Commit, br string, _ prRecord) bool {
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
