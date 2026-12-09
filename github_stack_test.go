package prstack

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ── unit tests for planGitHubStack ────────────────────────────────────────────

func TestPlanGitHubStack(t *testing.T) {
	mergedAt := "2026-12-09T02:58:38Z"
	openPR := func(n int, base, wantBase string) StackEntry {
		return StackEntry{
			Idx:        n,
			Branch:     fmt.Sprintf("b%d", n),
			BaseBranch: wantBase,
			PR:         PRInfo{Number: n, State: PRStateOpen, Base: base},
		}
	}
	newEntry := func(idx int, wantBase string) StackEntry {
		return StackEntry{Idx: idx, Branch: fmt.Sprintf("bnew%d", idx), BaseBranch: wantBase}
	}
	mkStack := func(num int, open bool, baseRef string, prs ...ghStackPRJSON) ghStackJSON {
		return ghStackJSON{
			ID:           num * 10,
			Number:       num,
			Open:         open,
			Base:         ghStackBaseJSON{Ref: baseRef},
			PullRequests: prs,
		}
	}
	prOpen := func(n int) ghStackPRJSON { return ghStackPRJSON{Number: n, State: "open"} }
	prMerged := func(n int) ghStackPRJSON { return ghStackPRJSON{Number: n, State: "closed", MergedAt: &mergedAt} }
	prClosed := func(n int) ghStackPRJSON { return ghStackPRJSON{Number: n, State: "closed"} }

	tests := []struct {
		name     string
		enabled  bool
		base     string
		entries  []StackEntry
		existing []ghStackJSON
		want     githubStackPlan
	}{
		{
			name:    "enabled brand new 2-PR stack",
			enabled: true, base: "main",
			entries: []StackEntry{newEntry(1, "main"), newEntry(2, "b1")},
			want:    githubStackPlan{},
		},
		{
			name:    "enabled unchanged stack kept in place",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), openPR(11, "b10", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{keepStack: 5, existingPrefixLen: 2},
		},
		{
			name:    "enabled pure top append kept and extended",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), openPR(11, "b10", "b10"), newEntry(3, "b11")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{keepStack: 5, existingPrefixLen: 2},
		},
		{
			name:    "enabled partially merged stack plus append kept",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(11, "main", "main"), newEntry(2, "b11")},
			existing: []ghStackJSON{mkStack(5, true, "main", prMerged(10), prOpen(11))},
			want:     githubStackPlan{keepStack: 5, existingPrefixLen: 1},
		},
		{
			name:    "enabled insert at bottom unstacks first",
			enabled: true, base: "main",
			entries:  []StackEntry{newEntry(1, "main"), openPR(10, "main", "bnew"), openPR(11, "b10", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled insert in middle unstacks first",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), newEntry(2, "b10"), openPR(11, "b10", "bnew")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled reorder unstacks first",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(11, "b10", "main"), openPR(10, "main", "b11")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled dropped PR unstacks first",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled base change on existing stacked PR unstacks first",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), openPR(11, "wrong-base", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled trunk base changed unstacks first",
			enabled: true, base: "release",
			entries:  []StackEntry{openPR(10, "release", "release"), openPR(11, "b10", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled closed unmerged PR in stack triggers unstack",
			enabled: true, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), openPR(12, "b10", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prClosed(11), prOpen(12))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "enabled multiple existing stacks unstacks all",
			enabled: true, base: "main",
			entries: []StackEntry{openPR(10, "main", "main"), openPR(11, "b10", "b10"), openPR(20, "b11", "b11")},
			existing: []ghStackJSON{
				mkStack(8, true, "main", prOpen(20)),
				mkStack(5, true, "main", prOpen(10), prOpen(11)),
			},
			want: githubStackPlan{unstack: []int{5, 8}},
		},
		{
			name:    "disabled unstacks all active stacks",
			enabled: false, base: "main",
			entries:  []StackEntry{openPR(10, "main", "main"), openPR(11, "b10", "b10")},
			existing: []ghStackJSON{mkStack(5, true, "main", prOpen(10), prOpen(11))},
			want:     githubStackPlan{unstack: []int{5}},
		},
		{
			name:    "disabled skips already-merged-only stack",
			enabled: false, base: "main",
			entries:  []StackEntry{openPR(12, "main", "main")},
			existing: []ghStackJSON{mkStack(5, false, "main", prMerged(10), prMerged(11))},
			want:     githubStackPlan{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := planGitHubStack(tc.enabled, tc.base, tc.entries, tc.existing)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("planGitHubStack() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// ── config and option precedence tests ────────────────────────────────────────

func TestGitHubStackConfigAndOverride(t *testing.T) {
	installDirectoryCommands(t)
	f := newDirectoryFixture(t, "ghstackcfg", "I1111111111111111111111111111111111111111", 10, false)

	// Default is true.
	s, err := Load(Options{Dir: f.dir})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if !s.GitHubStack {
		t.Fatalf("default GitHubStack = false, want true")
	}

	// Set via per-repo git config `prstack.github-stack`.
	if r := f.runner.git("config", "prstack.github-stack", "false"); r.Code != 0 {
		t.Fatalf("git config: %s", r.Stderr)
	}
	s, err = Load(Options{Dir: f.dir})
	if err != nil {
		t.Fatalf("Load config=false: %v", err)
	}
	if s.GitHubStack {
		t.Fatalf("config=false GitHubStack = true, want false")
	}

	// Explicit true option overrides git config false.
	yes := true
	s, err = Load(Options{Dir: f.dir, GitHubStack: &yes})
	if err != nil {
		t.Fatalf("Load override=true: %v", err)
	}
	if !s.GitHubStack {
		t.Fatalf("override=true GitHubStack = false, want true")
	}

	// Explicit false option overrides default true.
	if r := f.runner.git("config", "--unset", "prstack.github-stack"); r.Code != 0 {
		t.Fatalf("git config --unset: %s", r.Stderr)
	}
	no := false
	s, err = Load(Options{Dir: f.dir, GitHubStack: &no})
	if err != nil {
		t.Fatalf("Load override=false: %v", err)
	}
	if s.GitHubStack {
		t.Fatalf("override=false GitHubStack = true, want false")
	}
}

// ── stateful fake GitHub server (self-exec helper) ────────────────────────────

type fakeGHState struct {
	Repo            string             `json:"repo"`
	NextPR          int                `json:"next_pr"`
	NextStack       int                `json:"next_stack"`
	PRs             []prJSON           `json:"prs"`
	Stacks          []fakeGHStack      `json:"stacks"`
	Events          []string           `json:"events"`
	StacksNotFound  bool               `json:"stacks_not_found,omitempty"`
	UnstackError    string             `json:"unstack_error,omitempty"`
	CreateStackErr  string             `json:"create_stack_err,omitempty"`
}

type fakeGHStack struct {
	Number       int             `json:"number"`
	Open         bool            `json:"open"`
	BaseRef      string          `json:"base_ref"`
	PullRequests []ghStackPRJSON `json:"pull_requests"`
}

func (st fakeGHStack) toAPI() ghStackJSON {
	return ghStackJSON{
		ID:           st.Number * 100,
		Number:       st.Number,
		Open:         st.Open,
		Base:         ghStackBaseJSON{Ref: st.BaseRef},
		PullRequests: st.PullRequests,
	}
}

// TestFakeGHHelper runs as the fake `gh` executable when PRSTACK_FAKE_GH_STATE is set.
func TestFakeGHHelper(t *testing.T) {
	statePath := os.Getenv("PRSTACK_FAKE_GH_STATE")
	if statePath == "" {
		return
	}
	// Find "--" separator in os.Args.
	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		fmt.Fprintln(os.Stderr, "fake gh: missing -- separator")
		os.Exit(2)
	}
	args := os.Args[sep+1:]
	code := runFakeGH(statePath, args)
	os.Exit(code)
}

func loadFakeGHState(path string) (*fakeGHState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st fakeGHState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func saveFakeGHState(path string, st *fakeGHState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func runFakeGH(statePath string, args []string) int {
	st, err := loadFakeGHState(statePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake gh load: %v\n", err)
		return 1
	}
	if len(args) == 0 {
		return 1
	}

	findPR := func(num int) *prJSON {
		for i := range st.PRs {
			if st.PRs[i].Number == num {
				return &st.PRs[i]
			}
		}
		return nil
	}
	prInActiveStack := func(num int) int {
		for _, s := range st.Stacks {
			for _, pr := range s.PullRequests {
				if pr.Number == num && (pr.MergedAt == nil || *pr.MergedAt == "") {
					return s.Number
				}
			}
		}
		return 0
	}

	switch args[0] {
	case "pr":
		if len(args) < 2 {
			return 1
		}
		switch args[1] {
		case "list":
			st.Events = append(st.Events, "pr list")
			_ = saveFakeGHState(statePath, st)
			out, _ := json.Marshal(st.PRs)
			fmt.Println(string(out))
			return 0

		case "create":
			var head, base, title string
			draft := false
			for i := 2; i < len(args); i++ {
				switch args[i] {
				case "--head":
					i++
					head = args[i]
				case "--base":
					i++
					base = args[i]
				case "--title":
					i++
					title = args[i]
				case "--draft":
					draft = true
				case "--repo", "--body-file":
					i++
				}
			}
			bodyBytes, _ := io.ReadAll(os.Stdin)
			num := st.NextPR
			st.NextPR++
			prState := PRStateOpen
			if draft {
				prState = PRStateDraft
			}
			url := fmt.Sprintf("https://%s/pull/%d", st.Repo, num)
			st.PRs = append(st.PRs, prJSON{
				Number:      num,
				URL:         url,
				State:       prState,
				Title:       title,
				BaseRefName: base,
				IsDraft:     draft,
				HeadRefName: head,
				Body:        string(bodyBytes),
			})
			st.Events = append(st.Events, fmt.Sprintf("pr create #%d head=%s base=%s", num, head, base))
			_ = saveFakeGHState(statePath, st)
			fmt.Println(url)
			return 0

		case "edit":
			num, _ := strconv.Atoi(args[2])
			var title, newBase string
			for i := 3; i < len(args); i++ {
				switch args[i] {
				case "--title":
					i++
					title = args[i]
				case "--base":
					i++
					newBase = args[i]
				case "--repo", "--body-file":
					i++
				}
			}
			bodyBytes, _ := io.ReadAll(os.Stdin)
			pr := findPR(num)
			if pr == nil {
				fmt.Fprintf(os.Stderr, "PR #%d not found\n", num)
				return 1
			}
			// Enforce real GitHub behavior: PATCH base on a stacked PR returns 422
			// (even when setting it to the same value).
			if newBase != "" {
				if sn := prInActiveStack(num); sn != 0 {
					fmt.Fprintf(os.Stderr, "gh: Cannot change the base branch because the pull request is part of a stack (stack #%d) (HTTP 422)\n", sn)
					return 1
				}
				pr.BaseRefName = newBase
			}
			if title != "" {
				pr.Title = title
			}
			pr.Body = string(bodyBytes)
			ev := fmt.Sprintf("pr edit #%d", num)
			if newBase != "" {
				ev += " base=" + newBase
			}
			st.Events = append(st.Events, ev)
			_ = saveFakeGHState(statePath, st)
			return 0
		}

	case "api":
		method := "GET"
		var host, endpoint string
		hasInput := false
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--hostname":
				i++
				host = args[i]
			case "-X":
				i++
				method = args[i]
			case "-H":
				i++
			case "--input":
				i++
				hasInput = true
			default:
				endpoint = args[i]
			}
		}
		var stdinBytes []byte
		if hasInput {
			stdinBytes, _ = io.ReadAll(os.Stdin)
		}

		// Verify host/owner/repo matches expected repo.
		if !strings.HasPrefix(endpoint, "repos/") {
			fmt.Fprintf(os.Stderr, "unexpected endpoint %q\n", endpoint)
			return 1
		}
		rest := strings.TrimPrefix(endpoint, "repos/")
		parts := strings.SplitN(rest, "/", 3)
		if len(parts) != 3 {
			fmt.Fprintf(os.Stderr, "unexpected endpoint %q\n", endpoint)
			return 1
		}
		gotRepo := host + "/" + parts[0] + "/" + parts[1]
		if gotRepo != st.Repo {
			fmt.Fprintf(os.Stderr, "wrong repo %q, want %q\n", gotRepo, st.Repo)
			return 1
		}
		sub := parts[2]

		if st.StacksNotFound {
			st.Events = append(st.Events, fmt.Sprintf("api %s %s -> 404", method, sub))
			_ = saveFakeGHState(statePath, st)
			fmt.Fprintln(os.Stderr, "gh: Not Found (HTTP 404)")
			return 1
		}

		// GET stacks?pull_request=N
		if method == "GET" && strings.HasPrefix(sub, "stacks?pull_request=") {
			prNum, _ := strconv.Atoi(strings.TrimPrefix(sub, "stacks?pull_request="))
			st.Events = append(st.Events, fmt.Sprintf("api GET stacks?pull_request=%d", prNum))
			_ = saveFakeGHState(statePath, st)
			var matched []ghStackJSON
			for _, s := range st.Stacks {
				for _, pr := range s.PullRequests {
					if pr.Number == prNum {
						matched = append(matched, s.toAPI())
						break
					}
				}
			}
			if matched == nil {
				matched = []ghStackJSON{}
			}
			out, _ := json.Marshal(matched)
			fmt.Println(string(out))
			return 0
		}

		// POST stacks
		if method == "POST" && sub == "stacks" {
			if st.CreateStackErr != "" {
				fmt.Fprintln(os.Stderr, st.CreateStackErr)
				return 1
			}
			var req struct {
				PullRequests []int `json:"pull_requests"`
			}
			if err := json.Unmarshal(stdinBytes, &req); err != nil {
				fmt.Fprintf(os.Stderr, "bad json: %v\n", err)
				return 1
			}
			if len(req.PullRequests) < 2 {
				fmt.Fprintln(os.Stderr, "gh: Stack requires at least two pull requests (HTTP 422)")
				return 1
			}
			var stackPRs []ghStackPRJSON
			var baseRef string
			for i, num := range req.PullRequests {
				pr := findPR(num)
				if pr == nil {
					fmt.Fprintf(os.Stderr, "gh: PR #%d not found (HTTP 422)\n", num)
					return 1
				}
				if sn := prInActiveStack(num); sn != 0 {
					fmt.Fprintf(os.Stderr, "gh: PR #%d already in stack #%d (HTTP 422)\n", num, sn)
					return 1
				}
				if i == 0 {
					baseRef = pr.BaseRefName
				} else {
					prev := findPR(req.PullRequests[i-1])
					if pr.BaseRefName != prev.HeadRefName {
						fmt.Fprintf(os.Stderr, "gh: PR #%d base %q != PR #%d head %q (HTTP 422)\n",
							num, pr.BaseRefName, prev.Number, prev.HeadRefName)
						return 1
					}
				}
				stackPRs = append(stackPRs, ghStackPRJSON{
					Number: num,
					State:  "open",
					Draft:  pr.IsDraft,
				})
			}
			snum := st.NextStack
			st.NextStack++
			created := fakeGHStack{
				Number:       snum,
				Open:         true,
				BaseRef:      baseRef,
				PullRequests: stackPRs,
			}
			st.Stacks = append(st.Stacks, created)
			st.Events = append(st.Events, fmt.Sprintf("api POST stacks -> #%d %v", snum, req.PullRequests))
			_ = saveFakeGHState(statePath, st)
			out, _ := json.Marshal(created.toAPI())
			fmt.Println(string(out))
			return 0
		}

		// POST stacks/{n}/add
		if method == "POST" && strings.HasPrefix(sub, "stacks/") && strings.HasSuffix(sub, "/add") {
			mid := strings.TrimSuffix(strings.TrimPrefix(sub, "stacks/"), "/add")
			snum, _ := strconv.Atoi(mid)
			var req struct {
				PullRequests []int `json:"pull_requests"`
			}
			if err := json.Unmarshal(stdinBytes, &req); err != nil {
				return 1
			}
			var target *fakeGHStack
			for i := range st.Stacks {
				if st.Stacks[i].Number == snum {
					target = &st.Stacks[i]
					break
				}
			}
			if target == nil || !target.Open {
				fmt.Fprintf(os.Stderr, "gh: stack #%d not found or closed (HTTP 422)\n", snum)
				return 1
			}
			prevNum := target.PullRequests[len(target.PullRequests)-1].Number
			for _, num := range req.PullRequests {
				pr := findPR(num)
				prev := findPR(prevNum)
				if pr == nil || prev == nil || pr.BaseRefName != prev.HeadRefName {
					fmt.Fprintf(os.Stderr, "gh: PR #%d cannot append to #%d (HTTP 422)\n", num, prevNum)
					return 1
				}
				target.PullRequests = append(target.PullRequests, ghStackPRJSON{
					Number: num,
					State:  "open",
					Draft:  pr.IsDraft,
				})
				prevNum = num
			}
			st.Events = append(st.Events, fmt.Sprintf("api POST stacks/%d/add %v", snum, req.PullRequests))
			_ = saveFakeGHState(statePath, st)
			out, _ := json.Marshal(target.toAPI())
			fmt.Println(string(out))
			return 0
		}

		// POST stacks/{n}/unstack
		if method == "POST" && strings.HasPrefix(sub, "stacks/") && strings.HasSuffix(sub, "/unstack") {
			mid := strings.TrimSuffix(strings.TrimPrefix(sub, "stacks/"), "/unstack")
			snum, _ := strconv.Atoi(mid)
			if st.UnstackError != "" {
				st.Events = append(st.Events, fmt.Sprintf("api POST stacks/%d/unstack -> ERR", snum))
				_ = saveFakeGHState(statePath, st)
				fmt.Fprintln(os.Stderr, st.UnstackError)
				return 1
			}
			found := false
			keptStacks := st.Stacks[:0]
			for _, s := range st.Stacks {
				if s.Number != snum {
					keptStacks = append(keptStacks, s)
					continue
				}
				found = true
				var mergedOnly []ghStackPRJSON
				for _, pr := range s.PullRequests {
					if pr.MergedAt != nil && *pr.MergedAt != "" {
						mergedOnly = append(mergedOnly, pr)
					}
				}
				if len(mergedOnly) > 0 {
					s.Open = false
					s.PullRequests = mergedOnly
					keptStacks = append(keptStacks, s)
					out, _ := json.Marshal(s.toAPI())
					fmt.Println(string(out))
				}
			}
			if !found {
				fmt.Fprintf(os.Stderr, "gh: stack #%d not found (HTTP 404)\n", snum)
				return 1
			}
			st.Stacks = keptStacks
			st.Events = append(st.Events, fmt.Sprintf("api POST stacks/%d/unstack", snum))
			_ = saveFakeGHState(statePath, st)
			return 0
		}
	}

	fmt.Fprintf(os.Stderr, "fake gh: unsupported args %v\n", args)
	return 1
}

type fakeGHEnv struct {
	dir       string
	remote    string
	statePath string
	runner    commandRunner
}

func setupFakeGHEnv(t *testing.T, repo string) fakeGHEnv {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	root := t.TempDir()
	dir := filepath.Join(root, "work")
	remote := filepath.Join(root, "remote.git")
	statePath := filepath.Join(root, "gh-state.json")
	bin := filepath.Join(root, "bin")
	for _, p := range []string{dir, bin} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}

	initState := &fakeGHState{
		Repo:      repo,
		NextPR:    101,
		NextStack: 1,
		PRs:       []prJSON{},
		Stacks:    []fakeGHStack{},
	}
	if err := saveFakeGHState(statePath, initState); err != nil {
		t.Fatal(err)
	}

	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	// Wrapper for `git`: delegates everything to real git, except remote push URL
	// returns the configured GitHub repo URL.
	gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1 $2 $3" = 'remote get-url --push' ]; then
  printf 'https://%s.git\n'
  exit 0
fi
exec %q "$@"
`, repo, realGit)
	ghScript := fmt.Sprintf(`#!/bin/sh
exec env PRSTACK_FAKE_GH_STATE=%q %q -test.run=^TestFakeGHHelper$ -- "$@"
`, statePath, testBin)

	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitScript), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := commandRunner{dir: dir}
	git := func(args ...string) {
		t.Helper()
		if r := runner.git(args...); r.Code != 0 {
			t.Fatalf("git %v: %s", args, r.Stderr)
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	git("config", "commit.gpgSign", "false")
	git("config", "prstack.base", "main")
	git("config", "prstack.remote", "origin")
	git("config", "prstack.prefix", "topic")
	git("config", "prstack.draft", "false")
	git("commit", "--allow-empty", "-m", "base")
	git("init", "--bare", remote)
	git("remote", "add", "origin", remote)
	git("push", "origin", "main")
	git("checkout", "-b", "topic")

	return fakeGHEnv{dir: dir, remote: remote, statePath: statePath, runner: runner}
}

func (e fakeGHEnv) addCommit(t *testing.T, file, content, title, changeID string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, file), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if r := e.runner.git("add", file); r.Code != 0 {
		t.Fatalf("git add: %s", r.Stderr)
	}
	msg := title + "\n\nChange-Id: " + changeID
	if r := e.runner.git("commit", "-m", msg); r.Code != 0 {
		t.Fatalf("git commit: %s", r.Stderr)
	}
}

func (e fakeGHEnv) readState(t *testing.T) *fakeGHState {
	t.Helper()
	st, err := loadFakeGHState(e.statePath)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (e fakeGHEnv) clearEvents(t *testing.T) {
	t.Helper()
	st := e.readState(t)
	st.Events = nil
	if err := saveFakeGHState(e.statePath, st); err != nil {
		t.Fatal(err)
	}
}

// ── end-to-end GitHub stack lifecycle tests ───────────────────────────────────

func TestGitHubStackLifecycle(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
		id3 = "I3333333333333333333333333333333333333333"
		id0 = "I0000000000000000000000000000000000000000"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")

	// 1. Single commit -> creates PR #101, does NOT create a 1-PR GitHub stack.
	env.addCommit(t, "a.txt", "a\n", "first change", id1)
	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatalf("Load 1: %v", err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackNone || rep.GitHubStack.StackNumber != 0 {
		t.Fatalf("1-commit stack should not create GitHub stack: %+v", rep.GitHubStack)
	}

	// 2. Add commit 2 -> creates PR #102 and GitHub stack #1 ([101, 102]).
	env.clearEvents(t)
	env.addCommit(t, "b.txt", "b\n", "second change", id2)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	var sync2Logs []string
	rep, err = s.Sync(SyncOptions{
		Log: func(format string, args ...any) { sync2Logs = append(sync2Logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	const wantStack1URL = "https://github.com/example/project/stack/1"
	if rep.GitHubStack.Action != GitHubStackCreated || rep.GitHubStack.StackNumber != 1 ||
		rep.GitHubStack.StackURL != wantStack1URL ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{101, 102}) {
		t.Fatalf("Sync 2 GitHubStack = %+v, want created #1 (%s) [101 102]", rep.GitHubStack, wantStack1URL)
	}
	if !strings.Contains(strings.Join(sync2Logs, "\n"), "  "+wantStack1URL) {
		t.Fatalf("Sync 2 logs missing stack URL %s:\n%s", wantStack1URL, strings.Join(sync2Logs, "\n"))
	}

	// 3. Amend commit 2 (same stack shape) -> keeps stack #1 unchanged (no unstack, only 1 GET).
	env.clearEvents(t)
	if err := os.WriteFile(filepath.Join(env.dir, "b.txt"), []byte("b amended\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if r := env.runner.git("commit", "-a", "--amend", "--no-edit"); r.Code != 0 {
		t.Fatalf("amend: %s", r.Stderr)
	}
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatalf("Load 3: %v", err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 3: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnchanged || rep.GitHubStack.StackNumber != 1 ||
		rep.GitHubStack.StackURL != wantStack1URL {
		t.Fatalf("Sync 3 GitHubStack = %+v, want unchanged #1 (%s)", rep.GitHubStack, wantStack1URL)
	}
	st := env.readState(t)
	getCount := 0
	for _, ev := range st.Events {
		if strings.Contains(ev, "unstack") || strings.Contains(ev, "POST stacks") {
			t.Fatalf("unexpected stack write on unchanged amend: %v", st.Events)
		}
		if strings.HasPrefix(ev, "api GET stacks?") {
			getCount++
		}
	}
	if getCount != 1 {
		t.Fatalf("expected 1 deduplicated stack lookup, got %d: %v", getCount, st.Events)
	}

	// 4. Append commit 3 on top -> extends stack #1 via /add ([103]) without unstacking.
	env.clearEvents(t)
	env.addCommit(t, "c.txt", "c\n", "third change", id3)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatalf("Load 4: %v", err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 4: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackExtended || rep.GitHubStack.StackNumber != 1 ||
		rep.GitHubStack.StackURL != wantStack1URL ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{101, 102, 103}) {
		t.Fatalf("Sync 4 GitHubStack = %+v, want extended #1 (%s) [101 102 103]", rep.GitHubStack, wantStack1URL)
	}
	st = env.readState(t)
	for _, ev := range st.Events {
		if strings.Contains(ev, "unstack") {
			t.Fatalf("pure top append should not unstack: %v", st.Events)
		}
	}

	// 5. Insert a new commit at the bottom (splitting below #101) ->
	// MUST unstack #1 BEFORE editing #101's base (fake GH enforces 422 otherwise!),
	// then create #104, retarget #101 to #104's branch, and create stack #2 ([104, 101, 102, 103]).
	env.clearEvents(t)
	// Rebuild topic with new bottom commit id0, then cherry-pick id1, id2, id3.
	old1 := env.runner.git("rev-parse", "HEAD~2").Stdout
	old2 := env.runner.git("rev-parse", "HEAD~1").Stdout
	old3 := env.runner.git("rev-parse", "HEAD").Stdout
	if r := env.runner.git("reset", "--hard", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	env.addCommit(t, "zero.txt", "zero\n", "prep copy", id0)
	for _, sha := range []string{old1, old2, old3} {
		if r := env.runner.git("cherry-pick", sha); r.Code != 0 {
			t.Fatalf("cherry-pick %s: %s", sha, r.Stderr)
		}
	}
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatalf("Load 5: %v", err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 5 (insert at bottom): %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackRecreated || rep.GitHubStack.StackNumber != 2 ||
		rep.GitHubStack.StackURL != "https://github.com/example/project/stack/2" ||
		!reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{1}) ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{104, 101, 102, 103}) {
		t.Fatalf("Sync 5 GitHubStack = %+v, want recreated #2 unstacked=[1] prs=[104 101 102 103]", rep.GitHubStack)
	}
	st = env.readState(t)
	unstackIdx, firstEditOrCreateIdx, createStackIdx := -1, -1, -1
	for i, ev := range st.Events {
		if strings.Contains(ev, "stacks/1/unstack") && unstackIdx < 0 {
			unstackIdx = i
		}
		if (strings.HasPrefix(ev, "pr create") || strings.HasPrefix(ev, "pr edit")) && firstEditOrCreateIdx < 0 {
			firstEditOrCreateIdx = i
		}
		if strings.HasPrefix(ev, "api POST stacks -> #2") {
			createStackIdx = i
		}
	}
	if unstackIdx < 0 || firstEditOrCreateIdx < 0 || createStackIdx < 0 ||
		!(unstackIdx < firstEditOrCreateIdx && firstEditOrCreateIdx < createStackIdx) {
		t.Fatalf("wrong event order (unstack=%d edit/create=%d stackCreate=%d):\n%s",
			unstackIdx, firstEditOrCreateIdx, createStackIdx, strings.Join(st.Events, "\n"))
	}

	// 6. Disable GitHub stacks (`GitHubStack = false`) and sync -> unstacks #2 and does not recreate!
	env.clearEvents(t)
	no := false
	s, err = Load(Options{Dir: env.dir, GitHubStack: &no})
	if err != nil {
		t.Fatalf("Load 6: %v", err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 6 (disabled): %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnstacked || rep.GitHubStack.StackNumber != 0 ||
		!reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{2}) {
		t.Fatalf("Sync 6 GitHubStack = %+v, want unstacked [2]", rep.GitHubStack)
	}
	st = env.readState(t)
	if len(st.Stacks) != 0 {
		t.Fatalf("expected all stacks removed after sync with GitHubStack=false, got %+v", st.Stacks)
	}

	// 7. Second sync with GitHubStack=false is a clean no-op for GitHub stacks.
	env.clearEvents(t)
	s, err = Load(Options{Dir: env.dir, GitHubStack: &no})
	if err != nil {
		t.Fatalf("Load 7: %v", err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 7: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackNone || len(rep.GitHubStack.Unstacked) != 0 {
		t.Fatalf("Sync 7 GitHubStack = %+v, want none", rep.GitHubStack)
	}
}

func TestGitHubStackPartialMergePreservesStackAndAppend(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
		id3 = "I3333333333333333333333333333333333333333"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate PR #101 merging on GitHub (GitHub retargets #102 to main and marks #101 merged in stack #1).
	mergedAt := "2026-12-09T03:00:00Z"
	st := env.readState(t)
	st.PRs[0].State = PRStateMerged
	st.PRs[1].BaseRefName = "main"
	st.Stacks[0].PullRequests[0].State = "closed"
	st.Stacks[0].PullRequests[0].MergedAt = &mergedAt
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}

	// Advance main to include commit 1, rebase topic onto main, and add commit 3 on top.
	c1 := env.runner.git("rev-parse", "HEAD~1").Stdout
	if r := env.runner.git("branch", "-f", "main", c1); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("push", "origin", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	env.addCommit(t, "c.txt", "c\n", "third", id3)

	env.clearEvents(t)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync after partial merge: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackExtended || rep.GitHubStack.StackNumber != 1 ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{102, 103}) {
		t.Fatalf("GitHubStack = %+v, want extended #1 [102 103]", rep.GitHubStack)
	}
	st = env.readState(t)
	for _, ev := range st.Events {
		if strings.Contains(ev, "unstack") {
			t.Fatalf("partial merge + append should preserve stack #1: %v", st.Events)
		}
	}
}

func TestGitHubStackDryRunMakesNoWrites(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	// Create real stack #1 first.
	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Dry-run with GitHubStack=false should report planned unstack without mutating state.
	env.clearEvents(t)
	no := false
	s, err = Load(Options{Dir: env.dir, GitHubStack: &no})
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	rep, err := s.Sync(SyncOptions{
		DryRun: true,
		Log:    func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("DryRun Sync: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnstacked || !reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{1}) {
		t.Fatalf("DryRun GitHubStack = %+v, want unstacked [1]", rep.GitHubStack)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "[dry-run] would unstack GitHub stack #1") {
		t.Fatalf("missing dry-run unstack log:\n%s", strings.Join(logs, "\n"))
	}
	st := env.readState(t)
	if len(st.Stacks) != 1 {
		t.Fatalf("DryRun mutated stacks: %+v", st.Stacks)
	}
	for _, ev := range st.Events {
		if strings.Contains(ev, "POST") || strings.HasPrefix(ev, "pr edit") || strings.HasPrefix(ev, "pr create") {
			t.Fatalf("DryRun executed write %q: %v", ev, st.Events)
		}
	}
}

func TestGitHubStackUnsupported404DegradesGracefully(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	st := env.readState(t)
	st.StacksNotFound = true
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync on 404 Stacks API should succeed, got %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnsupported {
		t.Fatalf("GitHubStack.Action = %q, want %q", rep.GitHubStack.Action, GitHubStackUnsupported)
	}
	if len(rep.Entries) != 2 || rep.Entries[0].PRNumber != 101 || rep.Entries[1].PRNumber != 102 {
		t.Fatalf("PRs should still be synced on 404: %+v", rep.Entries)
	}
}

func TestGitHubStackUnstackFailureAbortsBeforePush(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate locked/queued stack returning 422 on unstack, while syncing with GitHubStack=false.
	st := env.readState(t)
	st.UnstackError = "gh: Stack cannot be unstacked because PRs are queued (HTTP 422)"
	st.Events = nil
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}
	// Amend commit 2 locally to verify it does NOT get pushed if unstack fails.
	if err := os.WriteFile(filepath.Join(env.dir, "b.txt"), []byte("should not push\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if r := env.runner.git("commit", "-a", "--amend", "--no-edit"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	newSHA := env.runner.git("rev-parse", "HEAD").Stdout

	no := false
	s, err = Load(Options{Dir: env.dir, GitHubStack: &no})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err == nil || !strings.Contains(err.Error(), "unstack GitHub stack #1") {
		t.Fatalf("want unstack error, got err=%v rep=%+v", err, rep)
	}
	if rep.GitHubStack.Action != GitHubStackFailed || len(rep.Entries) != 0 {
		t.Fatalf("expected abort before syncing entries, got rep=%+v", rep)
	}
	// Verify remote branch was NOT updated.
	remoteSHA := env.runner.git("--git-dir="+env.remote, "rev-parse", "refs/heads/"+s.Entries[1].Branch).Stdout
	if remoteSHA == newSHA {
		t.Fatalf("branch was pushed even though unstack failed")
	}
}

func TestGitHubStackDisableUnstacksOrphansWhenNoCommits(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Reset local branch to main (0 commits above base; #101 and #102 are open orphans).
	if r := env.runner.git("reset", "--hard", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}

	no := false
	s, err = Load(Options{Dir: env.dir, GitHubStack: &no})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Entries) != 0 || len(s.Orphans) != 2 {
		t.Fatalf("expected 0 entries and 2 orphans, got %d/%d", len(s.Entries), len(s.Orphans))
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync with 0 entries and GitHubStack=false: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnstacked || !reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{1}) {
		t.Fatalf("GitHubStack = %+v, want unstacked [1]", rep.GitHubStack)
	}
	if st := env.readState(t); len(st.Stacks) != 0 {
		t.Fatalf("expected stack #1 unstacked, got %+v", st.Stacks)
	}
}

func TestGitHubStackReorderAndDropToSingle(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Reorder [id1, id2] -> [id2, id1]. Must unstack #1 before retargeting bases, then create #2 ([102, 101]).
	c1 := env.runner.git("rev-parse", "HEAD~1").Stdout
	c2 := env.runner.git("rev-parse", "HEAD").Stdout
	if r := env.runner.git("reset", "--hard", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	for _, sha := range []string{c2, c1} {
		if r := env.runner.git("cherry-pick", sha); r.Code != 0 {
			t.Fatalf("cherry-pick %s: %s", sha, r.Stderr)
		}
	}
	env.clearEvents(t)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync after reorder: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackRecreated || rep.GitHubStack.StackNumber != 2 ||
		!reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{1}) ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{102, 101}) {
		t.Fatalf("reorder GitHubStack = %+v, want recreated #2 unstacked=[1] prs=[102 101]", rep.GitHubStack)
	}

	// Drop top commit (id1) so only 1 PR (#102) remains -> unstacks #2, does NOT create a 1-PR stack.
	if r := env.runner.git("reset", "--hard", "HEAD~1"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	env.clearEvents(t)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	rep, err = s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync after drop to 1: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackUnstacked || rep.GitHubStack.StackNumber != 0 ||
		!reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{2}) {
		t.Fatalf("drop-to-1 GitHubStack = %+v, want unstacked [2]", rep.GitHubStack)
	}
	if st := env.readState(t); len(st.Stacks) != 0 {
		t.Fatalf("expected 0 stacks after dropping to 1 PR, got %+v", st.Stacks)
	}
}

func TestSyncAutoRebasesPastLeadingMergedPR(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
		id3 = "I3333333333333333333333333333333333333333"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "shared.txt", "line1\n", "first", id1)
	env.addCommit(t, "shared.txt", "line1\nline2\n", "second", id2)

	// Initial sync creates #101 and #102 and stack #1.
	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate #101 landing on origin/main with a DIFFERENT commit SHA (just like
	// GitHub's rebase-and-merge or squash-and-merge), while GitHub retargets #102
	// to main and the user adds commit 3 locally WITHOUT rebasing first.
	origTopicHead := env.runner.git("rev-parse", "HEAD").Stdout
	if r := env.runner.git("checkout", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if err := os.WriteFile(filepath.Join(env.dir, "shared.txt"), []byte("line1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if r := env.runner.git("add", "shared.txt"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("commit", "-m", "first (squash-merged on GitHub)"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	mergedMainSHA := env.runner.git("rev-parse", "HEAD").Stdout
	if r := env.runner.git("push", "origin", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("checkout", "topic"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	_ = origTopicHead
	env.addCommit(t, "c.txt", "c\n", "third", id3)
	preRebaseHead := env.runner.git("rev-parse", "HEAD").Stdout

	mergedAt := "2026-12-09T03:30:00Z"
	st := env.readState(t)
	st.PRs[0].State = PRStateMerged
	st.PRs[1].BaseRefName = "main"
	st.Stacks[0].PullRequests[0].State = "closed"
	st.Stacks[0].PullRequests[0].MergedAt = &mergedAt
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}

	// Load sees [1]=MERGED, [2]=OPEN (BaseBranch=main), [3]=NEW (BaseBranch=#102).
	env.clearEvents(t)
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Entries) != 3 || s.Entries[0].PR.State != PRStateMerged {
		t.Fatalf("unexpected entries: %+v", s.Entries)
	}
	if s.Entries[1].BaseBranch != "main" {
		t.Fatalf("entry 2 BaseBranch = %q, want main", s.Entries[1].BaseBranch)
	}
	if s.Entries[2].BaseBranch != s.Entries[1].Branch {
		t.Fatalf("entry 3 BaseBranch = %q, want %q", s.Entries[2].BaseBranch, s.Entries[1].Branch)
	}

	// DryRun logs the planned rebase and leaves local HEAD and remote untouched.
	env.clearEvents(t)
	var dryLogs []string
	dryRep, err := s.Sync(SyncOptions{
		DryRun: true,
		Log:    func(format string, args ...any) { dryLogs = append(dryLogs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("DryRun Sync: %v", err)
	}
	if dryRep.RebasedOnto != "origin/main" || len(dryRep.Entries) != 2 || dryRep.GitHubStack.Action != GitHubStackExtended {
		t.Fatalf("DryRun report = %+v", dryRep)
	}
	if gotHead := env.runner.git("rev-parse", "HEAD").Stdout; gotHead != preRebaseHead {
		t.Fatalf("DryRun moved HEAD from %s to %s", preRebaseHead, gotHead)
	}

	// Real Sync auto-rebases onto origin/main, drops merged #101, pushes #102 & #103,
	// does NOT edit merged #101 or retarget #102 off main, and extends stack #1.
	env.clearEvents(t)
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync with auto-rebase: %v", err)
	}
	if rep.RebasedOnto != "origin/main" {
		t.Fatalf("RebasedOnto = %q, want origin/main", rep.RebasedOnto)
	}
	if len(rep.Entries) != 2 || rep.Entries[0].PRNumber != 102 || rep.Entries[1].PRNumber != 103 {
		t.Fatalf("Entries after auto-rebase = %+v", rep.Entries)
	}
	if rep.GitHubStack.Action != GitHubStackExtended || rep.GitHubStack.StackNumber != 1 ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{102, 103}) {
		t.Fatalf("GitHubStack = %+v, want extended #1 [102 103]", rep.GitHubStack)
	}
	// Verify local branch is now cleanly rooted on mergedMainSHA with 2 commits.
	if parent := env.runner.git("rev-parse", "HEAD~2").Stdout; parent != mergedMainSHA {
		t.Fatalf("HEAD~2 = %s, want mergedMainSHA %s", parent, mergedMainSHA)
	}
	// Verify merged PR #101 was never edited and #102 remained based on main.
	st = env.readState(t)
	if st.PRs[1].BaseRefName != "main" {
		t.Fatalf("#102 base = %q, want main", st.PRs[1].BaseRefName)
	}
	for _, ev := range st.Events {
		if strings.HasPrefix(ev, "pr edit #101") {
			t.Fatalf("edited merged PR #101: %v", st.Events)
		}
	}
}

func TestSyncAutoRebaseConflictAbortsCleanly(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "shared.txt", "line1\n", "first", id1)
	env.addCommit(t, "shared.txt", "line1\nline2-from-topic\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Land #101 on main PLUS a conflicting edit to shared.txt on main.
	if r := env.runner.git("checkout", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if err := os.WriteFile(filepath.Join(env.dir, "shared.txt"), []byte("line1\nline2-from-main-conflict\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if r := env.runner.git("add", "shared.txt"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("commit", "-m", "first + conflicting main change"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("push", "origin", "main"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	if r := env.runner.git("checkout", "topic"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	headBefore := env.runner.git("rev-parse", "HEAD").Stdout

	mergedAt := "2026-12-09T03:30:00Z"
	st := env.readState(t)
	st.PRs[0].State = PRStateMerged
	st.PRs[1].BaseRefName = "main"
	st.Stacks[0].PullRequests[0].State = "closed"
	st.Stacks[0].PullRequests[0].MergedAt = &mergedAt
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}

	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	env.clearEvents(t)
	_, err = s.Sync(SyncOptions{})
	if err == nil || !strings.Contains(err.Error(), "was not clean") || !strings.Contains(err.Error(), "git rebase origin/main") {
		t.Fatalf("want conflict/rebase-needed error, got %v", err)
	}
	// Working tree, HEAD, and rebase state must be completely clean/restored.
	if got := env.runner.git("rev-parse", "HEAD").Stdout; got != headBefore {
		t.Fatalf("HEAD changed after aborted rebase: got %s, want %s", got, headBefore)
	}
	if env.runner.hasInProgressGitOp() {
		t.Fatalf("rebase was not aborted cleanly")
	}
	if status := env.runner.git("status", "--porcelain").Stdout; status != "" {
		t.Fatalf("working tree dirty after aborted rebase:\n%s", status)
	}
	if evs := env.readState(t).Events; len(evs) != 0 {
		t.Fatalf("conflicting auto-rebase should not call gh: %v", evs)
	}
}

func TestSyncAutoRebaseRefusesDirtyTreeAndMidStackMerged(t *testing.T) {
	const (
		id1 = "I1111111111111111111111111111111111111111"
		id2 = "I2222222222222222222222222222222222222222"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "a.txt", "a\n", "first", id1)
	env.addCommit(t, "b.txt", "b\n", "second", id2)

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Case 1: leading merged PR + dirty tracked working tree.
	st := env.readState(t)
	st.PRs[0].State = PRStateMerged
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.dir, "b.txt"), []byte("uncommitted\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	env.clearEvents(t)
	if _, err := s.Sync(SyncOptions{}); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("dirty tree: want uncommitted changes error, got %v", err)
	}
	if evs := env.readState(t).Events; len(evs) != 0 {
		t.Fatalf("dirty tree should not call gh: %v", evs)
	}

	// Case 2: mid-stack merged PR (#102 merged while #101 below it is still open).
	if r := env.runner.git("checkout", "--", "b.txt"); r.Code != 0 {
		t.Fatal(r.Stderr)
	}
	st = env.readState(t)
	st.PRs[0].State = PRStateOpen
	st.PRs[1].State = PRStateMerged
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}
	s, err = Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	env.clearEvents(t)
	if _, err := s.Sync(SyncOptions{}); err == nil || !strings.Contains(err.Error(), "above unmerged commits") {
		t.Fatalf("mid-stack merged: want refusal error, got %v", err)
	}
	if evs := env.readState(t).Events; len(evs) != 0 {
		t.Fatalf("mid-stack merged should not call gh: %v", evs)
	}
}

func TestGitHubStackRepairsFaultyNonTrunkStackBase(t *testing.T) {
	const (
		id2 = "I2222222222222222222222222222222222222222"
		id3 = "I3333333333333333333333333333333333333333"
	)
	env := setupFakeGHEnv(t, "github.com/example/project")
	env.addCommit(t, "b.txt", "b\n", "second", id2)
	env.addCommit(t, "c.txt", "c\n", "third", id3)

	// Seed a faulty existing GitHub stack #9 whose root PR #102 targets a stale
	// merged branch instead of "main".
	b2 := "topic-22222222"
	b3 := "topic-33333333"
	st := env.readState(t)
	st.PRs = []prJSON{
		{
			Number: 102, URL: "https://github.com/example/project/pull/102",
			State: PRStateOpen, Title: "second", BaseRefName: "topic-11111111", HeadRefName: b2,
			Body: Manifest{Stack: "topic", Branch: b2, PR: 102, ChangeID: id2}.Serialize(),
		},
		{
			Number: 103, URL: "https://github.com/example/project/pull/103",
			State: PRStateOpen, Title: "third", BaseRefName: b2, HeadRefName: b3,
			Body: Manifest{Stack: "topic", Branch: b3, PR: 103, ChangeID: id3}.Serialize(),
		},
	}
	st.Stacks = []fakeGHStack{{
		Number: 9, Open: true, BaseRef: "topic-11111111",
		PullRequests: []ghStackPRJSON{
			{Number: 102, State: "open"},
			{Number: 103, State: "open"},
		},
	}}
	st.NextStack = 10
	if err := saveFakeGHState(env.statePath, st); err != nil {
		t.Fatal(err)
	}

	s, err := Load(Options{Dir: env.dir})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync repairing faulty stack: %v", err)
	}
	if rep.GitHubStack.Action != GitHubStackRecreated || rep.GitHubStack.StackNumber != 10 ||
		!reflect.DeepEqual(rep.GitHubStack.Unstacked, []int{9}) ||
		!reflect.DeepEqual(rep.GitHubStack.PullRequests, []int{102, 103}) {
		t.Fatalf("GitHubStack = %+v, want recreated #10 unstacked=[9] prs=[102 103]", rep.GitHubStack)
	}
	st = env.readState(t)
	if len(st.Stacks) != 1 || st.Stacks[0].BaseRef != "main" {
		t.Fatalf("recreated stack base = %+v, want main", st.Stacks)
	}
	if st.PRs[0].BaseRefName != "main" {
		t.Fatalf("PR #102 base = %q, want main", st.PRs[0].BaseRefName)
	}
}
