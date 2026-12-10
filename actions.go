package prstack

import (
	"fmt"
	"strconv"
)

// ── checkout ──────────────────────────────────────────────────────────────────

// Checkout creates entry n's local branch at the entry's commit if it does
// not exist, then runs git checkout with inherited standard streams.
func (s *Stack) Checkout(n int) error {
	if err := s.validateIdentity(); err != nil {
		return err
	}
	entry, err := s.Entry(n)
	if err != nil {
		return err
	}
	if !s.commands.localBranchExists(entry.Branch) {
		if _, err := s.commands.gitOutErr("branch", entry.Branch, entry.Commit.SHA); err != nil {
			return fmt.Errorf("git branch: %w", err)
		}
	}
	return s.commands.passthrough("git", "checkout", entry.Branch)
}

// ── open ──────────────────────────────────────────────────────────────────────

// Open opens entry n's pull request in a browser via gh pr view --web with
// inherited standard streams. It returns an error if n is out of range or
// has no associated PR.
func (s *Stack) Open(n int) error {
	entry, err := s.Entry(n)
	if err != nil {
		return err
	}
	if entry.PR.Number == 0 {
		return fmt.Errorf("no PR for entry %d — run Sync first", n)
	}
	repo, err := s.repository()
	if err != nil {
		return err
	}
	return s.commands.passthrough("gh", "pr", "view", strconv.Itoa(entry.PR.Number), "--repo", repo, "--web")
}

// ── link ──────────────────────────────────────────────────────────────────────

// Link binds 1-indexed entry n to an existing open stack PR identified by
// branch and persists the mapping into that PR's body manifest via gh pr edit.
// It updates s.Entries (setting MatchReason to [MatchManual], clearing
// Flagged, and updating the next entry's BaseBranch) and s.Orphans in place.
//
// Link requires [IdentityMatching] mode and returns an error if branch has
// no open PR, is already bound to another entry, or is merged or closed.
func (s *Stack) Link(n int, branch string) error {
	if err := s.validateIdentity(); err != nil {
		return err
	}
	if s.identity != IdentityMatching {
		return fmt.Errorf("Link requires IdentityMatching mode; IdentityChangeID binds PRs by Change-Id")
	}
	entry, err := s.Entry(n)
	if err != nil {
		return err
	}
	if branch == entry.Branch {
		return fmt.Errorf("entry %d is already linked to %s", n, branch)
	}
	for _, e := range s.Entries {
		if e.Idx != entry.Idx && e.Branch == branch {
			return fmt.Errorf("branch %s is already matched to entry %d — link that entry elsewhere first", branch, e.Idx)
		}
	}
	repo, err := s.repository()
	if err != nil {
		return err
	}
	prs, err := s.commands.collectPRs(s.Prefix, repo)
	if err != nil {
		return err
	}
	rec, ok := prs[branch]
	if !ok || rec.PR.Number == 0 {
		return fmt.Errorf("no PR found for branch %s — run Sync first, or create the PR", branch)
	}
	if rec.PR.State == PRStateMerged || rec.PR.State == PRStateClosed {
		return fmt.Errorf("PR #%d is %s — cannot link to it", rec.PR.Number, rec.PR.State)
	}

	man := Manifest{
		Stack:     s.Prefix,
		Branch:    branch,
		PR:        rec.PR.Number,
		Slot:      entry.Idx,
		Title:     entry.Commit.Title,
		Author:    entry.Commit.Author,
		ChangeID:  entry.Commit.ChangeID,
		PatchID:   entry.Commit.PatchID,
		CommitSHA: entry.Commit.SHA,
	}
	body := joinBodyManifest(StripManifest(rec.PR.Body), man.Serialize())
	if err := s.commands.ghEditPR(repo, rec.PR.Number, entry.Commit.Title, body, ""); err != nil {
		return fmt.Errorf("gh pr edit: %w", err)
	}

	// Rebind the entry and keep the chain and orphan list consistent for
	// library callers that sync this Stack without loading it again.
	orphans := s.Orphans[:0]
	for _, orphan := range s.Orphans {
		if orphan.Branch != branch {
			orphans = append(orphans, orphan)
		}
	}
	if entry.PR.Number != 0 && entry.PR.Number != rec.PR.Number {
		orphans = append(orphans, Orphan{Branch: entry.Branch, PR: entry.PR})
	}
	s.Orphans = orphans
	entry.Branch = branch
	entry.PR = prInfoFromJSON(rec.PR)
	entry.MatchReason = MatchManual
	entry.Flagged = false
	if n < len(s.Entries) {
		s.Entries[n].BaseBranch = branch
	}
	return nil
}

// ── clean ─────────────────────────────────────────────────────────────────────

// CleanOptions configures [Stack.Clean].
type CleanOptions struct {
	// DryRun plans branch deletions without deleting local or remote branches.
	DryRun bool
	// Log, if non-nil, receives formatted progress lines without trailing newlines.
	Log func(format string, args ...any)
}

func (o CleanOptions) logf(format string, args ...any) {
	if o.Log != nil {
		o.Log(format, args...)
	}
}

// CleanRemoval records one branch deletion attempted by [Stack.Clean].
type CleanRemoval struct {
	Branch string
	Ref    string // human-readable PR summary such as "#12 MERGED (orphaned)"
	Err    error  // non-nil if local or remote branch deletion failed
}

// CleanReport summarizes the outcome of [Stack.Clean].
type CleanReport struct {
	// Removed lists every branch deletion attempted.
	Removed []CleanRemoval
	// OpenOrphans lists orphaned branches whose PRs remain open or draft.
	// Clean leaves those branches untouched.
	OpenOrphans []Orphan
	// DryRun reports whether deletions were skipped because [CleanOptions.DryRun] was set.
	DryRun bool
}

// Clean deletes local and remote branches for stack entries and orphans whose
// PRs are merged or closed. Orphaned branches whose PRs remain open or draft
// are left untouched and reported in [CleanReport.OpenOrphans]. Per-branch
// deletion failures are recorded on each [CleanRemoval.Err].
func (s *Stack) Clean(o CleanOptions) (*CleanReport, error) {
	if err := s.validateIdentity(); err != nil {
		return nil, err
	}
	report := &CleanReport{DryRun: o.DryRun}
	remove := func(branch, ref string) {
		o.logf("  %s [%s]", branch, ref)
		var err error
		if !o.DryRun {
			err = s.commands.deleteStackBranch(s.Remote, branch)
		}
		report.Removed = append(report.Removed, CleanRemoval{Branch: branch, Ref: ref, Err: err})
	}

	// Current entries whose PRs were merged/closed.
	for _, entry := range s.Entries {
		if entry.PR.State != PRStateMerged && entry.PR.State != PRStateClosed {
			continue
		}
		remove(entry.Branch, fmt.Sprintf("#%d %s", entry.PR.Number, entry.PR.State))
	}

	// Orphaned branches (commit gone from the stack entirely).
	for _, orph := range s.Orphans {
		if orph.PR.State == PRStateMerged || orph.PR.State == PRStateClosed {
			remove(orph.Branch, fmt.Sprintf("#%d %s (orphaned)", orph.PR.Number, orph.PR.State))
		} else {
			report.OpenOrphans = append(report.OpenOrphans, orph)
		}
	}
	return report, nil
}

func (runner commandRunner) deleteStackBranch(remote, branch string) error {
	if runner.localBranchExists(branch) {
		if r := runner.git("branch", "-D", branch); r.Code != 0 {
			return fmt.Errorf("git branch -D: %s", r.Stderr)
		}
	}
	if runner.remoteBranchExists(remote, branch) {
		if r := runner.git("push", remote, "--delete", branch); r.Code != 0 {
			return fmt.Errorf("git push --delete: %s", r.Stderr)
		}
	}
	return nil
}
