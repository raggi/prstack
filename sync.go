package prstack

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ── sync ──────────────────────────────────────────────────────────────────────

// SyncOptions configures [Stack.Sync].
type SyncOptions struct {
	// DryRun plans all rebase, push, PR, and GitHub stack actions without
	// modifying local branches, remote refs, or GitHub PRs.
	DryRun bool
	// Log, if non-nil, receives streaming progress lines without trailing
	// newlines while Sync runs.
	Log func(format string, args ...any)
}

func (o SyncOptions) logf(format string, args ...any) {
	if o.Log != nil {
		o.Log(format, args...)
	}
}

// SyncAction describes the outcome recorded on an [EntryResult] by [Stack.Sync].
type SyncAction string

const (
	// ActionPushed indicates a branch was pushed without a subsequent PR
	// create or edit. Sync currently always creates, updates, or fails a PR
	// after pushing.
	ActionPushed SyncAction = "pushed"
	// ActionPRCreated indicates a branch was pushed and a new PR was created.
	ActionPRCreated SyncAction = "pr-created"
	// ActionPRUpdated indicates a branch was pushed and an existing PR was updated.
	ActionPRUpdated SyncAction = "pr-updated"
	// ActionFailed indicates pushing or updating the PR failed; see [EntryResult.Err].
	ActionFailed SyncAction = "failed"
)

// EntryResult records the outcome of syncing one [StackEntry].
type EntryResult struct {
	Idx         int
	Commit      Commit
	PushedSHA   string // commit SHA pushed to Branch; differs from Commit.SHA when StripChangeID rewrites commits
	Branch      string
	BaseBranch  string
	Action      SyncAction
	PRNumber    int    // 0 if no PR exists
	PRURL       string // empty if no PR exists
	PRState     string // one of the PRState* constants, or empty if no PR exists
	MatchReason string // one of the Match* constants
	Flagged     bool
	Err         error // non-nil when Action is ActionFailed
}

// SyncReport summarizes the outcome of [Stack.Sync].
type SyncReport struct {
	// DryRun reports whether remote and local mutations were skipped because
	// [SyncOptions.DryRun] was set.
	DryRun bool
	// Entries holds one [EntryResult] per synced stack entry, in stack order.
	Entries []EntryResult
	// Orphans lists stack PRs matched by no local commit. Sync leaves them
	// untouched.
	Orphans []Orphan
	// RebasedOnto is the upstream ref (such as "origin/main") onto which Sync
	// rebased (or in DryRun, would rebase) the local branch to drop leading
	// commits whose PRs already merged.
	RebasedOnto string
	// GitHubStack records the outcome of reconciling GitHub's native pull
	// request stack.
	GitHubStack GitHubStackResult
}

// Sync pushes each stack entry's branch to the remote, creates or updates its
// pull request with a refreshed [Manifest] comment, and chains each PR's base
// branch to the entry below it. Sync updates s.Entries in place with created
// PR metadata and updated base branches.
//
// Sync validates commit identities and preflight checks before modifying
// local or remote state. In [IdentityMatching] mode, Sync refuses to create
// new PRs while unmatched open or draft stack PRs exist; call [Stack.Link]
// to bind an existing PR or close dropped PRs first.
//
// If a leading prefix of local commits matches already-merged PRs, Sync
// fetches the upstream base and runs a clean git rebase --onto to drop those
// commits before reloading s.Entries and s.Orphans and proceeding. Sync
// returns an error without modifying remote state if a merged PR appears
// above unmerged commits, if a git operation is already in progress, if the
// working tree has tracked uncommitted changes, or if the rebase conflicts
// (in which case the rebase is aborted).
//
// When [Stack.GitHubStack] is true, Sync maintains unmerged entries in a
// native GitHub pull request stack. In-place updates and top appends keep or
// extend the existing stack, while structural changes unstack before pushing
// and retargeting and then recreate the stack when at least two unmerged PRs
// remain. When [Stack.GitHubStack] is false, Sync unstacks any existing
// GitHub stack containing the stack's PRs. If the repository returns HTTP 404
// for the Stacks API, Sync records [GitHubStackUnsupported] and succeeds.
//
// Per-entry push and PR failures are recorded in [EntryResult.Err] with
// [ActionFailed] and do not abort remaining entries. The returned error
// reports preflight, auto-rebase, or GitHub stack failures; when a GitHub
// stack operation fails, Sync may return both a partial [*SyncReport] and a
// non-nil error.
func (s *Stack) Sync(o SyncOptions) (*SyncReport, error) {
	if err := s.validateIdentity(); err != nil {
		return nil, err
	}
	report := &SyncReport{DryRun: o.DryRun, Orphans: s.Orphans}

	dryTag := ""
	if o.DryRun {
		dryTag = "[dry-run] "
	}

	// Validate preflight conditions before any local rebase or remote writes.
	if err := s.validateSyncPreflight(); err != nil {
		return nil, err
	}

	// If local commits still match already-merged PRs, try a clean rebase onto
	// the latest upstream base before pushing or touching GitHub PRs/stacks.
	mergedPrefix, midStackMerged := leadingMergedPrefix(s.Entries)
	if len(midStackMerged) > 0 {
		baseRef := s.upstreamBaseRef()
		return nil, fmt.Errorf("refusing to sync: merged PRs appear above unmerged commits (%s); rebase onto %s manually",
			formatMergedEntries(midStackMerged), baseRef)
	}
	if len(mergedPrefix) > 0 {
		baseRef := s.upstreamBaseRef()
		if o.DryRun {
			report.RebasedOnto = baseRef
			o.logf("%swould rebase onto %s to drop merged PRs: %s", dryTag, baseRef, formatMergedEntries(mergedPrefix))
		} else {
			repo, err := s.repository()
			if err != nil {
				return nil, err
			}
			rebasedOnto, err := s.rebasePastMerged(repo, mergedPrefix, o)
			if err != nil {
				return nil, err
			}
			report.RebasedOnto = rebasedOnto
			report.Orphans = s.Orphans
			if err := s.validateIdentity(); err != nil {
				return nil, err
			}
			if err := s.validateSyncPreflight(); err != nil {
				return nil, err
			}
		}
	}

	existingOpenPRs := s.existingOpenPRNumbers()
	if len(s.Entries) == 0 {
		if s.GitHubStack || len(existingOpenPRs) == 0 {
			return report, nil
		}
		repo, err := s.repository()
		if err != nil {
			return nil, err
		}
		existingStacks, err := s.commands.discoverGitHubStacks(repo, existingOpenPRs)
		if errors.Is(err, errGitHubStacksUnsupported) {
			return report, nil
		}
		if err != nil {
			return nil, fmt.Errorf("discover GitHub stacks: %w", err)
		}
		plan := planGitHubStack(false, s.Base, nil, existingStacks)
		if err := s.unstackPlanned(repo, plan.unstack, "GitHub stacks disabled", o, &report.GitHubStack); err != nil {
			return report, err
		}
		if len(report.GitHubStack.Unstacked) > 0 {
			report.GitHubStack.Action = GitHubStackUnstacked
		}
		return report, nil
	}

	for _, e := range s.Entries {
		if e.PR.Number != 0 && e.PR.State == PRStateMerged && !o.DryRun {
			baseRef := s.upstreamBaseRef()
			return nil, fmt.Errorf("refusing to sync while local branch still contains merged PR %s (PR #%d); rebase onto %s manually",
				e.Branch, e.PR.Number, baseRef)
		}
	}

	repo, err := s.repository()
	if err != nil {
		return nil, err
	}

	// Discover and plan GitHub native stack reconciliation before any push or
	// PR base edit. GitHub blocks base-branch changes (422) on stacked PRs, so
	// structural changes and disabled stacks must unstack first.
	var existingStacks []ghStackJSON
	stacksUnsupported := false
	if len(existingOpenPRs) > 0 {
		existingStacks, err = s.commands.discoverGitHubStacks(repo, existingOpenPRs)
		if errors.Is(err, errGitHubStacksUnsupported) {
			stacksUnsupported = true
			if s.GitHubStack {
				report.GitHubStack.Action = GitHubStackUnsupported
				o.logf("⚠ GitHub Stacks API unavailable on this repository; continuing without native stack")
			}
		} else if err != nil {
			return nil, fmt.Errorf("discover GitHub stacks: %w", err)
		}
	}

	stackPlan := planGitHubStack(s.GitHubStack, s.Base, s.Entries, existingStacks)
	if !stacksUnsupported && len(stackPlan.unstack) > 0 {
		reason := "stack structure changed"
		if !s.GitHubStack {
			reason = "GitHub stacks disabled"
		}
		if err := s.unstackPlanned(repo, stackPlan.unstack, reason, o, &report.GitHubStack); err != nil {
			return report, err
		}
	}

	pushSHAs := make([]string, len(s.Entries))
	stripped := make([]bool, len(s.Entries))
	for i, e := range s.Entries {
		pushSHAs[i] = e.Commit.SHA
	}
	if s.StripChangeID {
		if o.DryRun {
			rewritten := false
			for i, e := range s.Entries {
				if rewritten || e.Commit.ChangeID != "" {
					stripped[i] = true
					rewritten = true
				}
			}
		} else {
			parentSHA := s.forkSHA
			if parentSHA == "" && s.Entries[0].Commit.SHA != "" {
				if r := s.commands.git("rev-parse", "--verify", s.Entries[0].Commit.SHA+"^"); r.Code == 0 {
					parentSHA = r.Stdout
				}
			}
			rewritten := false
			for i, e := range s.Entries {
				sha, didRewrite, err := s.commands.strippedCommit(e.Commit.SHA, parentSHA, rewritten)
				if err != nil {
					return nil, fmt.Errorf("strip Change-Id on commit %d (%s): %w", e.Idx, shortSHA(e.Commit.SHA), err)
				}
				pushSHAs[i] = sha
				stripped[i] = didRewrite
				parentSHA = sha
				rewritten = rewritten || didRewrite
			}
		}
	}

	stackedPush := s.GitHubStack && !stacksUnsupported &&
		(stackPlan.keepStack != 0 || len(desiredUnmergedEntries(s.Entries)) >= 2)

	for i := range s.Entries {
		entry := &s.Entries[i]
		if o.DryRun && entry.PR.Number != 0 && entry.PR.State == PRStateMerged {
			continue
		}
		pushSHA := pushSHAs[i]
		res := EntryResult{
			Idx:         entry.Idx,
			Commit:      entry.Commit,
			PushedSHA:   pushSHA,
			Branch:      entry.Branch,
			BaseBranch:  entry.BaseBranch,
			MatchReason: entry.MatchReason,
			Flagged:     entry.Flagged,
			PRNumber:    entry.PR.Number,
			PRURL:       entry.PR.URL,
			PRState:     entry.PR.State,
		}
		fail := func(err error) {
			res.Action, res.Err = ActionFailed, err
			report.Entries = append(report.Entries, res)
		}

		o.logf("")
		o.logf("[%d/%d] %s [%s]", entry.Idx, len(s.Entries), entry.Commit.Title, entry.MatchReason)
		if entry.Flagged {
			o.logf("  ⚠ matched by title only — verify this is the right PR")
		}

		// Push.
		action := "create"
		if s.commands.localBranchExists(entry.Branch) {
			action = "update"
		}
		stripNote := ""
		if stripped[i] {
			stripNote = ", strip Change-Id"
		}
		o.logf("  %sbranch %s (%s%s) → push %s", dryTag, entry.Branch, action, stripNote, s.Remote)
		if err := s.commands.pushBranch(s.Remote, entry.Branch, pushSHA, o.DryRun, stackedPush); err != nil {
			o.logf("  ✗ push failed: %v", err)
			fail(err)
			continue
		}
		if !o.DryRun {
			o.logf("  ✓ pushed %s", entry.Branch)
		}
		res.Action = ActionPushed

		body := prBodyFor(entry, s.Prefix)

		if entry.PR.Number != 0 {
			// Update existing PR (title, body+manifest, base if changed).
			baseChanged := entry.PR.Base != "" && entry.PR.Base != entry.BaseBranch
			newBase := ""
			if baseChanged {
				newBase = entry.BaseBranch
			}
			updates := []string{"title", "body"}
			if baseChanged {
				updates = append(updates, fmt.Sprintf("base → %s", entry.BaseBranch))
			}
			if !o.DryRun {
				if err := s.commands.ghEditPR(repo, entry.PR.Number, entry.Commit.Title, body, newBase); err != nil {
					o.logf("  ✗ gh pr edit: %v", err)
					fail(err)
					continue
				}
				if baseChanged {
					entry.PR.Base = entry.BaseBranch
				}
			}
			o.logf("  %s✓ PR #%d updated (%s)", dryTag, entry.PR.Number, strings.Join(updates, ", "))
			if entry.PR.URL != "" {
				o.logf("    %s", entry.PR.URL)
			}
			res.Action = ActionPRUpdated
		} else {
			// Create new PR — body already carries the manifest.
			if o.DryRun {
				o.logf("  %swould create PR: head=%s base=%s", dryTag, entry.Branch, entry.BaseBranch)
				res.Action = ActionPRCreated
				report.Entries = append(report.Entries, res)
				continue
			}
			num, url, err := s.commands.ghCreatePR(repo, entry.Branch, entry.BaseBranch,
				entry.Commit.Title, body, s.Draft)
			if err != nil {
				o.logf("  ✗ gh pr create: %v", err)
				fail(err)
				continue
			}
			entry.PR.Number = num
			entry.PR.URL = url
			entry.PR.Base = entry.BaseBranch
			entry.PR.State = PRStateOpen
			if s.Draft {
				entry.PR.State = PRStateDraft
			}
			res.PRNumber, res.PRURL, res.PRState = num, url, entry.PR.State
			res.Action = ActionPRCreated
			o.logf("  ✓ PR #%d created%s", num, draftNote(s.Draft))
			o.logf("    %s", url)
		}
		report.Entries = append(report.Entries, res)
	}

	if err := s.reconcileGitHubStack(repo, stackPlan, stacksUnsupported, o, report); err != nil {
		return report, err
	}
	return report, nil
}

func (s *Stack) validateSyncPreflight() error {
	branches := make(map[string]bool)
	hasNew := false
	for _, e := range s.Entries {
		if branches[e.Branch] {
			return fmt.Errorf("multiple commits map to branch %s; resolve the branch-name collision before syncing", e.Branch)
		}
		branches[e.Branch] = true
		hasNew = hasNew || e.PR.Number == 0
	}
	if hasNew && s.identity == IdentityMatching {
		var open []string
		for _, orphan := range s.Orphans {
			if orphan.PR.State == PRStateOpen || orphan.PR.State == PRStateDraft {
				open = append(open, fmt.Sprintf("%s (PR #%d)", orphan.Branch, orphan.PR.Number))
			}
		}
		if len(open) > 0 {
			return fmt.Errorf("refusing to create new PRs while open stack PRs have no matching commit: %s; a rewritten commit may have lost its mapping; use prstack link N BRANCH to reuse a PR, or close dropped PRs before syncing", strings.Join(open, ", "))
		}
	}
	return nil
}

func leadingMergedPrefix(entries []StackEntry) (prefix, midStack []StackEntry) {
	seenUnmerged := false
	for _, e := range entries {
		if e.PR.Number != 0 && e.PR.State == PRStateMerged {
			if seenUnmerged {
				midStack = append(midStack, e)
			} else {
				prefix = append(prefix, e)
			}
		} else {
			seenUnmerged = true
		}
	}
	return prefix, midStack
}

func formatMergedEntries(entries []StackEntry) string {
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = fmt.Sprintf("%s (PR #%d)", e.Branch, e.PR.Number)
	}
	return strings.Join(parts, ", ")
}

func (s *Stack) upstreamBaseRef() string {
	if s.Remote != "" && s.Base != "" {
		return s.Remote + "/" + s.Base
	}
	if s.Base != "" {
		return s.Base
	}
	return "main"
}

func (runner commandRunner) hasInProgressGitOp() bool {
	for _, name := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD"} {
		r := runner.git("rev-parse", "--git-path", name)
		if r.Code != 0 || r.Stdout == "" {
			continue
		}
		p := r.Stdout
		if !filepath.IsAbs(p) && runner.dir != "" {
			p = filepath.Join(runner.dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// rebasePastMerged fetches the latest upstream base and attempts a clean
// `git rebase --onto <upstream> <lastMergedSHA>` to drop the leading merged
// commits. On any failure or conflict, it aborts the rebase so the working
// tree and branch remain unchanged and returns an actionable error.
func (s *Stack) rebasePastMerged(repo string, mergedPrefix []StackEntry, o SyncOptions) (string, error) {
	mergedDesc := formatMergedEntries(mergedPrefix)
	baseRef := s.upstreamBaseRef()

	if s.commands.hasInProgressGitOp() {
		return "", fmt.Errorf("cannot auto-rebase onto %s to drop merged PRs (%s): a git rebase or merge is already in progress; resolve it and rebase onto %s manually",
			baseRef, mergedDesc, baseRef)
	}
	if st := s.commands.git("status", "--porcelain", "--untracked-files=no"); st.Code != 0 {
		return "", fmt.Errorf("cannot check working tree state before rebasing onto %s: %s", baseRef, st.Stderr)
	} else if strings.TrimSpace(st.Stdout) != "" {
		return "", fmt.Errorf("cannot auto-rebase onto %s to drop merged PRs (%s): working tree has uncommitted changes; commit or stash them and rebase onto %s manually",
			baseRef, mergedDesc, baseRef)
	}

	if s.Remote != "" && s.Base != "" {
		if fr := s.commands.git("fetch", s.Remote, s.Base, "--quiet"); fr.Code != 0 {
			return "", fmt.Errorf("cannot fetch %s before auto-rebasing past merged PRs (%s): %s",
				baseRef, mergedDesc, fr.Stderr)
		}
	}
	targetRef := baseRef
	if r := s.commands.git("rev-parse", "--verify", targetRef); r.Code != 0 {
		if s.Base != "" && s.commands.git("rev-parse", "--verify", s.Base).Code == 0 {
			targetRef = s.Base
		} else {
			return "", fmt.Errorf("cannot auto-rebase onto %s to drop merged PRs (%s): base ref not found; rebase manually",
				baseRef, mergedDesc)
		}
	}

	lastMergedSHA := mergedPrefix[len(mergedPrefix)-1].Commit.SHA
	if lastMergedSHA == "" || s.commands.git("merge-base", "--is-ancestor", lastMergedSHA, "HEAD").Code != 0 {
		return "", fmt.Errorf("cannot auto-rebase onto %s to drop merged PRs (%s): merged commit is not an ancestor of HEAD; rebase onto %s manually",
			targetRef, mergedDesc, targetRef)
	}

	if r := s.commands.git("rebase", "--onto", targetRef, lastMergedSHA); r.Code != 0 {
		s.commands.git("rebase", "--abort")
		return "", fmt.Errorf("auto-rebase onto %s to drop merged PRs (%s) was not clean (aborted; branch unchanged); rebase needed: run `git rebase %s`",
			targetRef, mergedDesc, targetRef)
	}

	o.logf("✓ rebased onto %s (dropped merged PRs: %s)", targetRef, mergedDesc)

	fork, err := s.commands.findForkSHA(s.Remote, s.Base)
	if err != nil {
		return targetRef, fmt.Errorf("reload stack after rebase onto %s: %w", targetRef, err)
	}
	commits, err := s.commands.commitsSince(fork)
	if err != nil {
		return targetRef, fmt.Errorf("reload commits after rebase onto %s: %w", targetRef, err)
	}
	reloaded, err := s.commands.buildStack(commits, s.Prefix, s.Base, repo, s.identity)
	if err != nil {
		return targetRef, fmt.Errorf("reconcile stack after rebase onto %s: %w", targetRef, err)
	}
	s.Entries = reloaded.Entries
	s.Orphans = reloaded.Orphans
	s.forkSHA = fork
	return targetRef, nil
}

func (s *Stack) existingOpenPRNumbers() []int {
	var nums []int
	seen := make(map[int]bool)
	add := func(n int) {
		if n != 0 && !seen[n] {
			seen[n] = true
			nums = append(nums, n)
		}
	}
	for _, e := range s.Entries {
		if e.PR.Number != 0 && isUnmergedEntry(e) {
			add(e.PR.Number)
		}
	}
	for _, orph := range s.Orphans {
		if orph.PR.Number != 0 && isOpenPRState(orph.PR.State) {
			add(orph.PR.Number)
		}
	}
	return nums
}

func (s *Stack) unstackPlanned(repo string, stackNums []int, reason string, o SyncOptions, res *GitHubStackResult) error {
	dryTag := ""
	if o.DryRun {
		dryTag = "[dry-run] "
	}
	for _, num := range stackNums {
		if o.DryRun {
			o.logf("%swould unstack GitHub stack #%d (%s)", dryTag, num, reason)
		} else {
			if err := s.commands.ghUnstack(repo, num); err != nil {
				res.Action = GitHubStackFailed
				res.Err = fmt.Errorf("unstack GitHub stack #%d: %w", num, err)
				o.logf("✗ unstack GitHub stack #%d failed: %v", num, err)
				return res.Err
			}
			o.logf("✓ unstacked GitHub stack #%d (%s)", num, reason)
		}
		res.Unstacked = append(res.Unstacked, num)
	}
	return nil
}

func (s *Stack) reconcileGitHubStack(repo string, plan githubStackPlan, unsupported bool, o SyncOptions, report *SyncReport) error {
	res := &report.GitHubStack
	dryTag := ""
	if o.DryRun {
		dryTag = "[dry-run] "
	}

	if !s.GitHubStack {
		if len(res.Unstacked) > 0 {
			res.Action = GitHubStackUnstacked
		}
		return nil
	}
	if unsupported {
		res.Action = GitHubStackUnsupported
		return nil
	}

	failedByIdx := make(map[int]error, len(report.Entries))
	for _, er := range report.Entries {
		if er.Err != nil {
			failedByIdx[er.Idx] = er.Err
		}
	}

	var unmergedEntries []StackEntry
	var finalPRs []int
	for _, e := range s.Entries {
		if !isUnmergedEntry(e) {
			continue
		}
		unmergedEntries = append(unmergedEntries, e)
		if failedByIdx[e.Idx] != nil {
			res.Action = GitHubStackFailed
			res.Err = fmt.Errorf("cannot update GitHub stack: entry %d failed to sync", e.Idx)
			o.logf("")
			o.logf("⚠ skipping GitHub stack update: one or more unmerged PRs failed to sync")
			return nil
		}
		if !o.DryRun && e.PR.Number == 0 {
			res.Action = GitHubStackFailed
			res.Err = fmt.Errorf("cannot update GitHub stack: entry %d has no PR number", e.Idx)
			o.logf("")
			o.logf("⚠ skipping GitHub stack update: entry %d has no PR number", e.Idx)
			return nil
		}
		if e.PR.Number != 0 {
			finalPRs = append(finalPRs, e.PR.Number)
		}
	}
	unmergedCount := len(unmergedEntries)
	if unmergedCount >= 2 && !unmergedChainValid(s.Base, unmergedEntries) {
		res.Action = GitHubStackFailed
		res.Err = fmt.Errorf("cannot update GitHub stack: unmerged PRs do not form a contiguous chain rooted on %s", s.Base)
		o.logf("")
		o.logf("⚠ skipping GitHub stack update: unmerged PRs do not form a contiguous chain rooted on %s", s.Base)
		return res.Err
	}

	if plan.keepStack != 0 {
		res.StackNumber = plan.keepStack
		res.StackURL = githubStackURL(repo, plan.keepStack)
		res.PullRequests = finalPRs
		addedCount := unmergedCount - plan.existingPrefixLen
		if addedCount <= 0 {
			res.Action = GitHubStackUnchanged
			o.logf("")
			o.logf("%s✓ GitHub stack #%d already up to date", dryTag, plan.keepStack)
			if res.StackURL != "" {
				o.logf("  %s", res.StackURL)
			}
			return nil
		}
		if o.DryRun {
			res.Action = GitHubStackExtended
			o.logf("")
			o.logf("%swould add %d PR(s) to GitHub stack #%d", dryTag, addedCount, plan.keepStack)
			if res.StackURL != "" {
				o.logf("  %s", res.StackURL)
			}
			return nil
		}
		toAdd := finalPRs[plan.existingPrefixLen:]
		if _, err := s.commands.ghAddToStack(repo, plan.keepStack, toAdd); err != nil {
			if errors.Is(err, errGitHubStacksUnsupported) {
				res.Action = GitHubStackUnsupported
				o.logf("")
				o.logf("⚠ GitHub Stacks API unavailable on this repository; continuing without native stack")
				return nil
			}
			res.Action = GitHubStackFailed
			res.Err = fmt.Errorf("add to GitHub stack #%d: %w", plan.keepStack, err)
			o.logf("")
			o.logf("✗ GitHub stack #%d update failed: %v", plan.keepStack, err)
			return res.Err
		}
		res.Action = GitHubStackExtended
		o.logf("")
		o.logf("✓ GitHub stack #%d updated (added %s)", plan.keepStack, formatPRList(toAdd))
		if res.StackURL != "" {
			o.logf("  %s", res.StackURL)
		}
		return nil
	}

	if unmergedCount < 2 {
		if len(res.Unstacked) > 0 {
			res.Action = GitHubStackUnstacked
		}
		return nil
	}

	action := GitHubStackCreated
	if len(res.Unstacked) > 0 {
		action = GitHubStackRecreated
	}
	if o.DryRun {
		res.Action = action
		res.PullRequests = finalPRs
		o.logf("")
		o.logf("%swould create GitHub stack (%d PRs)", dryTag, unmergedCount)
		return nil
	}

	created, err := s.commands.ghCreateStack(repo, finalPRs)
	if err != nil {
		if errors.Is(err, errGitHubStacksUnsupported) {
			res.Action = GitHubStackUnsupported
			o.logf("")
			o.logf("⚠ GitHub Stacks API unavailable on this repository; continuing without native stack")
			return nil
		}
		res.Action = GitHubStackFailed
		res.Err = fmt.Errorf("create GitHub stack: %w", err)
		o.logf("")
		o.logf("✗ GitHub stack create failed: %v", err)
		return res.Err
	}
	res.Action = action
	res.StackNumber = created.Number
	res.StackURL = githubStackURL(repo, created.Number)
	res.PullRequests = finalPRs
	o.logf("")
	if created.Number != 0 {
		o.logf("✓ GitHub stack #%d created (%s)", created.Number, formatPRList(finalPRs))
		if res.StackURL != "" {
			o.logf("  %s", res.StackURL)
		}
	} else {
		o.logf("✓ GitHub stack created (%s)", formatPRList(finalPRs))
	}
	return nil
}

func draftNote(draft bool) string {
	if draft {
		return " (draft)"
	}
	return ""
}

// stripChangeIDFromMessage removes Change-Id trailer lines from a raw commit
// message and trims any trailing blank lines left behind.
func stripChangeIDFromMessage(raw string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	changed := false
	for _, ln := range lines {
		if changeIDLineRe.MatchString(ln) {
			changed = true
			continue
		}
		out = append(out, ln)
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return "\n", changed
	}
	return strings.Join(out, "\n") + "\n", changed
}

// strippedCommit returns a commit object identical to sha except that any
// Change-Id trailer is removed and its first parent is reparented to newParent.
// Preserving raw author/committer timestamps keeps the resulting SHA
// deterministic across repeated Sync calls.
func (runner commandRunner) strippedCommit(sha, newParent string, parentChanged bool) (string, bool, error) {
	r := runner.git("show", "-s", "--date=raw", "--format=%an%x00%ae%x00%ad%x00%cn%x00%ce%x00%cd%x00%B", sha)
	if r.Code != 0 {
		return "", false, fmt.Errorf("git show: %s", r.Stderr)
	}
	parts := strings.SplitN(r.Stdout, "\x00", 7)
	if len(parts) != 7 {
		return "", false, fmt.Errorf("unexpected git show output for %s", sha)
	}
	cleanMsg, msgChanged := stripChangeIDFromMessage(parts[6])
	if !msgChanged && !parentChanged {
		return sha, false, nil
	}

	args := []string{"git", "commit-tree", sha + "^{tree}"}
	pr := runner.git("rev-list", "--parents", "-n", "1", sha)
	if pr.Code != 0 {
		return "", false, fmt.Errorf("git rev-list --parents: %s", pr.Stderr)
	}
	parents := strings.Fields(pr.Stdout)
	if newParent != "" {
		args = append(args, "-p", newParent)
	} else if len(parents) > 1 {
		args = append(args, "-p", parents[1])
	}
	for _, extra := range parents[min(len(parents), 2):] {
		args = append(args, "-p", extra)
	}

	env := []string{
		"GIT_AUTHOR_NAME=" + parts[0],
		"GIT_AUTHOR_EMAIL=" + parts[1],
		"GIT_AUTHOR_DATE=" + parts[2],
		"GIT_COMMITTER_NAME=" + parts[3],
		"GIT_COMMITTER_EMAIL=" + parts[4],
		"GIT_COMMITTER_DATE=" + parts[5],
	}
	cr := runner.runCmdWithEnv(cleanMsg, env, args...)
	if cr.Code != 0 {
		return "", false, fmt.Errorf("git commit-tree: %s", cr.Stderr)
	}
	return strings.TrimSpace(cr.Stdout), true, nil
}

// pushBranch points the local branch at sha and force-pushes it.
// When stackedPush is true and the branch already exists on the remote, it
// sends `-o pull.stacked` so GitHub preserves approvals on tree-same rebases,
// falling back cleanly if the remote does not support push options.
func (runner commandRunner) pushBranch(remote, branch, sha string, dryRun, stackedPush bool) error {
	if dryRun {
		return nil
	}
	if runner.localBranchExists(branch) {
		r := runner.git("branch", "-f", branch, sha)
		if r.Code != 0 {
			return fmt.Errorf("branch -f: %s", r.Stderr)
		}
	} else {
		r := runner.git("branch", branch, sha)
		if r.Code != 0 {
			return fmt.Errorf("branch: %s", r.Stderr)
		}
	}
	refspec := branch + ":" + branch
	if stackedPush && runner.remoteBranchExists(remote, branch) {
		r := runner.git("push", remote, refspec, "--force-with-lease", "-o", "pull.stacked")
		if r.Code == 0 {
			return nil
		}
		if !strings.Contains(r.Stderr, "does not support push options") {
			if r := runner.git("push", remote, refspec, "--force", "-o", "pull.stacked"); r.Code == 0 {
				return nil
			}
		}
	}
	// Try force-with-lease first; fall back to --force for brand-new branches
	// where there's no remote tracking ref yet.
	r := runner.git("push", remote, refspec, "--force-with-lease")
	if r.Code != 0 {
		r = runner.git("push", remote, refspec, "--force")
		if r.Code != 0 {
			return fmt.Errorf("push: %s", r.Stderr)
		}
	}
	return nil
}

var prURLRe = regexp.MustCompile(`/pull/(\d+)`)

func (runner commandRunner) ghCreatePR(repo, branch, base, title, body string, draft bool) (int, string, error) {
	args := []string{"gh", "pr", "create",
		"--repo", repo,
		"--head", branch,
		"--base", base,
		"--title", title,
		"--body-file", "-",
	}
	if draft {
		args = append(args, "--draft")
	}
	r := runner.runCmd(body, args...)
	if r.Code != 0 {
		return 0, "", fmt.Errorf("%s", r.Stderr)
	}
	url := strings.TrimSpace(r.Stdout)
	m := prURLRe.FindStringSubmatch(url)
	num := 0
	if m != nil {
		num, _ = strconv.Atoi(m[1])
	}
	return num, url, nil
}

func (runner commandRunner) ghEditPR(repo string, number int, title, body, newBase string) error {
	args := []string{"gh", "pr", "edit", strconv.Itoa(number),
		"--repo", repo,
		"--title", title,
		"--body-file", "-",
	}
	if newBase != "" {
		args = append(args, "--base", newBase)
	}
	r := runner.runCmd(body, args...)
	if r.Code != 0 {
		return fmt.Errorf("%s", r.Stderr)
	}
	return nil
}
