package prstack

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ── GitHub native stack types ─────────────────────────────────────────────────

// GitHubStackAction describes what [Stack.Sync] did, or in dry-run mode would
// do, to the native GitHub pull request stack.
type GitHubStackAction string

const (
	// GitHubStackNone indicates no native GitHub stack action was needed,
	// such as fewer than two unmerged PRs with no existing stack, or stacks
	// disabled with nothing to unstack.
	GitHubStackNone GitHubStackAction = ""
	// GitHubStackUnchanged indicates an existing GitHub stack already matched.
	GitHubStackUnchanged GitHubStackAction = "unchanged"
	// GitHubStackCreated indicates Sync created a new GitHub stack.
	GitHubStackCreated GitHubStackAction = "created"
	// GitHubStackExtended indicates Sync appended PRs to an existing GitHub stack.
	GitHubStackExtended GitHubStackAction = "extended"
	// GitHubStackRecreated indicates Sync unstacked existing stack(s) and created a new one.
	GitHubStackRecreated GitHubStackAction = "recreated"
	// GitHubStackUnstacked indicates Sync unstacked existing stack(s) without creating a new one.
	GitHubStackUnstacked GitHubStackAction = "unstacked"
	// GitHubStackUnsupported indicates the repository or host returned HTTP 404 for the Stacks API.
	GitHubStackUnsupported GitHubStackAction = "unsupported"
	// GitHubStackFailed indicates a GitHub Stacks API operation failed; see [GitHubStackResult.Err].
	GitHubStackFailed GitHubStackAction = "failed"
)

// GitHubStackResult records the outcome of reconciling GitHub's native pull
// request stack during [Stack.Sync].
type GitHubStackResult struct {
	Action       GitHubStackAction
	StackNumber  int    // active GitHub stack number after Sync, or 0 if none or dry-run create
	StackURL     string // web URL for the active GitHub stack, or empty if none
	Unstacked    []int  // GitHub stack numbers unstacked during Sync
	PullRequests []int  // unmerged PR numbers in the stack, bottom to top
	Err          error  // non-nil when Action is GitHubStackFailed
}

func githubStackURL(repo string, number int) string {
	if repo == "" || number <= 0 {
		return ""
	}
	return fmt.Sprintf("https://%s/stack/%d", repo, number)
}

// ── REST API wire types ───────────────────────────────────────────────────────

type ghStackJSON struct {
	ID           int             `json:"id"`
	Number       int             `json:"number"`
	Open         bool            `json:"open"`
	Base         ghStackBaseJSON `json:"base"`
	PullRequests []ghStackPRJSON `json:"pull_requests"`
}

type ghStackBaseJSON struct {
	Ref string `json:"ref"`
}

type ghStackPRJSON struct {
	Number   int     `json:"number"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	MergedAt *string `json:"merged_at"`
}

// unmergedPRNumbers returns the PR numbers in st that have not merged (in
// bottom-to-top order). Closed-unmerged PRs are included because GitHub keeps
// them in the stack (blocking upper PRs) until unstacked.
func (st ghStackJSON) unmergedPRNumbers() []int {
	var nums []int
	for _, pr := range st.PullRequests {
		if pr.MergedAt != nil && *pr.MergedAt != "" {
			continue
		}
		nums = append(nums, pr.Number)
	}
	return nums
}

// ── planning ──────────────────────────────────────────────────────────────────

type githubStackPlan struct {
	// unstack lists existing GitHub stack numbers that must be unstacked
	// before pushing branches or retargeting PR bases.
	unstack []int
	// keepStack is the existing stack number that remains valid and can be
	// kept as-is or extended via /add, or 0 if no stack is kept.
	keepStack int
	// existingPrefixLen is how many leading desired unmerged entries are
	// already members of keepStack.
	existingPrefixLen int
}

func isUnmergedEntry(e StackEntry) bool {
	return e.PR.Number == 0 || (e.PR.State != PRStateMerged && e.PR.State != PRStateClosed)
}

func isOpenPRState(state string) bool {
	return state == PRStateOpen || state == PRStateDraft
}

// desiredUnmergedEntries returns the entries that represent unmerged changes
// (either open/draft PRs or new commits awaiting PR creation).
func desiredUnmergedEntries(entries []StackEntry) []StackEntry {
	var out []StackEntry
	for _, e := range entries {
		if isUnmergedEntry(e) {
			out = append(out, e)
		}
	}
	return out
}

// planGitHubStack decides before any push or PR mutation whether existing
// GitHub stacks must be unstacked or can be kept/extended in place.
//
// GitHub rejects PATCH base-branch updates (HTTP 422) on any PR that belongs
// to a native stack, and only supports append-only updates (/add). Therefore,
// any change other than leaving the existing stack's unmerged PRs in the exact
// same bottom-to-top prefix (with unchanged bases) requires unstacking first.
func planGitHubStack(enabled bool, base string, entries []StackEntry, existing []ghStackJSON) githubStackPlan {
	var active []ghStackJSON
	for _, st := range existing {
		if len(st.unmergedPRNumbers()) > 0 {
			active = append(active, st)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Number < active[j].Number })

	unstackAll := func() []int {
		if len(active) == 0 {
			return nil
		}
		nums := make([]int, len(active))
		for i, st := range active {
			nums[i] = st.Number
		}
		return nums
	}

	if !enabled {
		return githubStackPlan{unstack: unstackAll()}
	}

	desired := desiredUnmergedEntries(entries)
	if len(active) == 1 {
		st := active[0]
		have := st.unmergedPRNumbers()
		if canKeepGitHubStack(st, have, base, desired) {
			return githubStackPlan{
				keepStack:         st.Number,
				existingPrefixLen: len(have),
			}
		}
	}

	return githubStackPlan{unstack: unstackAll()}
}

func canKeepGitHubStack(st ghStackJSON, have []int, base string, desired []StackEntry) bool {
	if !st.Open || len(have) == 0 || len(have) > len(desired) {
		return false
	}
	if !unmergedChainValid(base, desired) {
		return false
	}
	if st.Base.Ref != "" && st.Base.Ref != base {
		return false
	}
	for i, prNum := range have {
		e := desired[i]
		if e.PR.Number != prNum {
			return false
		}
		if e.PR.Base != "" && e.PR.Base != e.BaseBranch {
			return false
		}
	}
	return true
}

// unmergedChainValid reports whether desired forms a contiguous base-to-head
// chain rooted on base (so GitHub will create a stack rooted on base rather
// than on an orphaned, merged, or closed branch).
func unmergedChainValid(base string, desired []StackEntry) bool {
	if len(desired) == 0 {
		return false
	}
	if base != "" && desired[0].BaseBranch != base {
		return false
	}
	for i := 1; i < len(desired); i++ {
		if desired[i].BaseBranch != desired[i-1].Branch {
			return false
		}
	}
	return true
}

// ── GitHub Stacks REST API via `gh api` ───────────────────────────────────────

var errGitHubStacksUnsupported = errors.New("GitHub Stacks API not available")

func splitRepo(repo string) (host, ownerRepo string, err error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", fmt.Errorf("invalid GitHub repository %q", repo)
	}
	return parts[0], parts[1] + "/" + parts[2], nil
}

func isGHAPINotFound(r runResult) bool {
	return strings.Contains(r.Stderr, "HTTP 404") ||
		strings.Contains(r.Stderr, "404 Not Found")
}

func (runner commandRunner) ghAPI(repo, method, endpoint, stdin string) (string, error) {
	host, ownerRepo, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	path := fmt.Sprintf("repos/%s/%s", ownerRepo, strings.TrimPrefix(endpoint, "/"))
	args := []string{"gh", "api",
		"--hostname", host,
		"-H", "Accept: application/vnd.github+json",
	}
	if method != "" && method != "GET" {
		args = append(args, "-X", method)
	}
	if stdin != "" {
		args = append(args, "--input", "-")
	}
	args = append(args, path)

	r := runner.runCmd(stdin, args...)
	if r.Code != 0 {
		if isGHAPINotFound(r) {
			return "", fmt.Errorf("%w: %s", errGitHubStacksUnsupported, r.Stderr)
		}
		return "", fmt.Errorf("gh api %s: %s", path, r.Stderr)
	}
	return r.Stdout, nil
}

func (runner commandRunner) ghListStacksForPR(repo string, prNumber int) ([]ghStackJSON, error) {
	out, err := runner.ghAPI(repo, "GET", "stacks?pull_request="+strconv.Itoa(prNumber), "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var stacks []ghStackJSON
	if err := json.Unmarshal([]byte(out), &stacks); err != nil {
		return nil, fmt.Errorf("cannot parse GitHub stacks response: %w", err)
	}
	return stacks, nil
}

func (runner commandRunner) ghCreateStack(repo string, prNumbers []int) (ghStackJSON, error) {
	payload, err := json.Marshal(struct {
		PullRequests []int `json:"pull_requests"`
	}{PullRequests: prNumbers})
	if err != nil {
		return ghStackJSON{}, err
	}
	out, err := runner.ghAPI(repo, "POST", "stacks", string(payload))
	if err != nil {
		return ghStackJSON{}, err
	}
	var st ghStackJSON
	if strings.TrimSpace(out) != "" {
		if err := json.Unmarshal([]byte(out), &st); err != nil {
			return ghStackJSON{}, fmt.Errorf("cannot parse created GitHub stack response: %w", err)
		}
	}
	return st, nil
}

func (runner commandRunner) ghAddToStack(repo string, stackNumber int, prNumbers []int) (ghStackJSON, error) {
	payload, err := json.Marshal(struct {
		PullRequests []int `json:"pull_requests"`
	}{PullRequests: prNumbers})
	if err != nil {
		return ghStackJSON{}, err
	}
	out, err := runner.ghAPI(repo, "POST", fmt.Sprintf("stacks/%d/add", stackNumber), string(payload))
	if err != nil {
		return ghStackJSON{}, err
	}
	var st ghStackJSON
	if strings.TrimSpace(out) != "" {
		if err := json.Unmarshal([]byte(out), &st); err != nil {
			return ghStackJSON{}, fmt.Errorf("cannot parse updated GitHub stack response: %w", err)
		}
	}
	return st, nil
}

func (runner commandRunner) ghUnstack(repo string, stackNumber int) error {
	_, err := runner.ghAPI(repo, "POST", fmt.Sprintf("stacks/%d/unstack", stackNumber), "")
	return err
}

// discoverGitHubStacks finds all existing GitHub stacks containing any of the
// given PR numbers. PRs already returned inside an earlier stack are skipped so
// an already-stacked chain takes only a single API call.
func (runner commandRunner) discoverGitHubStacks(repo string, prNumbers []int) ([]ghStackJSON, error) {
	seenPR := make(map[int]bool, len(prNumbers))
	byStack := make(map[int]ghStackJSON)
	for _, num := range prNumbers {
		if num == 0 || seenPR[num] {
			continue
		}
		stacks, err := runner.ghListStacksForPR(repo, num)
		if err != nil {
			return nil, err
		}
		seenPR[num] = true
		for _, st := range stacks {
			byStack[st.Number] = st
			for _, pr := range st.PullRequests {
				seenPR[pr.Number] = true
			}
		}
	}
	out := make([]ghStackJSON, 0, len(byStack))
	for _, st := range byStack {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func formatPRList(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(parts, ", ")
}
