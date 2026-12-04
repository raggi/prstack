package prstack

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ── sync ──────────────────────────────────────────────────────────────────────

// SyncOptions controls a Sync run.
type SyncOptions struct {
	// DryRun plans every action (push, PR create/edit) but executes none.
	DryRun bool
	// Log, if set, receives streaming progress lines while Sync runs
	// (one line per format call, no trailing newline).  Use it to render
	// progress as it happens; inspect the returned SyncReport afterwards
	// for structured results.
	Log func(format string, args ...any)
}

func (o SyncOptions) logf(format string, args ...any) {
	if o.Log != nil {
		o.Log(format, args...)
	}
}

// SyncAction describes what Sync did (or, in DryRun, would do) per entry.
type SyncAction string

const (
	ActionPushed    SyncAction = "pushed"     // branch pushed (PR existed or not yet created)
	ActionPRCreated SyncAction = "pr-created" // PR created
	ActionPRUpdated SyncAction = "pr-updated" // PR title/body/base updated
	ActionFailed    SyncAction = "failed"     // entry skipped after an error; see Err
)

// EntryResult is the outcome of syncing one stack entry.
type EntryResult struct {
	Idx         int
	Commit      Commit
	PushedSHA   string // commit SHA pushed to Branch (differs from Commit.SHA when StripChangeID rewrites commits)
	Branch      string
	BaseBranch  string
	Action      SyncAction
	PRNumber    int    // 0 if none
	PRURL       string // "" if none
	PRState     string
	MatchReason string
	Flagged     bool
	Err         error // set when Action == ActionFailed
}

// SyncReport is the outcome of a Sync run.
type SyncReport struct {
	// DryRun is true when no actions were executed.
	DryRun bool
	// Entries holds one EntryResult per stack entry, in stack order.
	Entries []EntryResult
	// Orphans are the stack PRs matched by no local commit.  Sync never
	// touches them; see Clean, Link, or close them yourself.
	Orphans []Orphan
}

// Sync pushes every entry's branch to the remote and creates or updates its
// PR, rewriting the hidden manifest so future syncs match exactly.  Each
// entry's PR base is chained to the branch below it.
//
// Sync revalidates commit identities before making any changes. In matching
// mode it also rejects new entries alongside unmatched open PRs. Use
// [Stack.Link] to recover a lost mapping, or close dropped PRs.
// Per-entry failures are recorded in EntryResult.Err and do not abort the
// run. The returned error reports failures before any action.
func (s *Stack) Sync(o SyncOptions) (*SyncReport, error) {
	if err := s.validateIdentity(); err != nil {
		return nil, err
	}
	report := &SyncReport{DryRun: o.DryRun, Orphans: s.Orphans}
	if len(s.Entries) == 0 {
		return report, nil
	}

	branches := make(map[string]bool)
	hasNew := false
	for _, e := range s.Entries {
		if branches[e.Branch] {
			return nil, fmt.Errorf("multiple commits map to branch %s; resolve the branch-name collision before syncing", e.Branch)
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
			return nil, fmt.Errorf("refusing to create new PRs while open stack PRs have no matching commit: %s; a rewritten commit may have lost its mapping; use prstack link N BRANCH to reuse a PR, or close dropped PRs before syncing", strings.Join(open, ", "))
		}
	}

	repo, err := s.repository()
	if err != nil {
		return nil, err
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

	dryTag := ""
	if o.DryRun {
		dryTag = "[dry-run] "
	}

	for i := range s.Entries {
		entry := &s.Entries[i]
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
		if err := s.commands.pushBranch(s.Remote, entry.Branch, pushSHA, o.DryRun); err != nil {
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

	return report, nil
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
func (runner commandRunner) pushBranch(remote, branch, sha string, dryRun bool) error {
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
	// Try force-with-lease first; fall back to --force for brand-new branches
	// where there's no remote tracking ref yet.
	refspec := branch + ":" + branch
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
