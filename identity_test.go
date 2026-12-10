package prstack

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testChangeIDA = "I1111111111111111111111111111111111111111"
	testChangeIDB = "I2222222222222222222222222222222222222222"
)

func TestValidateCommitIdentities(t *testing.T) {
	for _, tt := range []struct {
		name    string
		commits []Commit
		want    error
	}{
		{"empty stack", nil, nil},
		{"valid", []Commit{{ChangeID: testChangeIDA}, {ChangeID: testChangeIDB}}, nil},
		{"missing", []Commit{{SHA: "aaaaaaaa", Title: "missing"}}, ErrMissingChangeID},
		{"mixed", []Commit{{ChangeID: testChangeIDA}, {SHA: "bbbbbbbb", Title: "missing"}}, ErrMissingChangeID},
		{"invalid", []Commit{{ChangeID: "not-a-change-id"}}, ErrInvalidChangeID},
		{"duplicate", []Commit{{ChangeID: testChangeIDA}, {ChangeID: testChangeIDA}}, ErrDuplicateChangeID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateCommitIdentities(tt.commits, IdentityChangeID); !errors.Is(err, tt.want) {
				t.Fatalf("strict validation = %v, want %v", err, tt.want)
			}
			if err := validateCommitIdentities(tt.commits, IdentityMatching); err != nil {
				t.Fatalf("matching mode unexpectedly requires IDs: %v", err)
			}
		})
	}
}

func TestStrictBuildRejectsMissingIDsBeforePRLookup(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "commands")
	t.Setenv("COMMAND_LOG", log)
	for _, name := range []string{"git", "gh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho invoked >> \"$COMMAND_LOG\"\nexit 1\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	commits := []Commit{{ChangeID: testChangeIDA}, {SHA: "bbbbbbbb", Title: "no trailer"}}
	if _, err := (commandRunner{}).buildStack(commits, "topic", "main", "github.com/example/ex", IdentityChangeID); !errors.Is(err, ErrMissingChangeID) || !strings.Contains(err.Error(), "commit 2") {
		t.Fatalf("want missing-ID error identifying commit 2, got %v", err)
	}
	if _, err := Load(Options{Identity: IdentityMode(255)}); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("identity preflight ran commands: %s, %v", data, err)
	}
}

func TestReconcileByChangeIDIgnoresOtherHints(t *testing.T) {
	c := Commit{SHA: "aaaaaaaa", Title: "same title", Author: "same author", PatchID: "same patch", ChangeID: testChangeIDA}
	prs := map[string]prRecord{
		"topic-aaaaaaaa": mkRec("topic-aaaaaaaa", 1, &Manifest{
			Stack: "topic", Title: c.Title, Author: c.Author, PatchID: c.PatchID, CommitSHA: c.SHA,
		}),
	}
	stack, err := reconcileByChangeID([]Commit{c}, "topic", "main", prs)
	if err != nil {
		t.Fatal(err)
	}
	e := stack.Entries[0]
	if e.PR.Number != 0 || e.MatchReason != MatchNew || e.Branch != "topic-11111111" || len(stack.Orphans) != 1 {
		t.Fatalf("strict mode used a non-ID hint: %+v", stack)
	}
	// The matching mode remains available explicitly for the same input.
	matched := reconcile([]Commit{c}, "topic", "main", prs, nil)
	if matched.Entries[0].PR.Number != 1 || matched.identity != IdentityMatching {
		t.Fatalf("matching mode did not retain its reconciliation: %+v", matched)
	}
}

func TestReconcileByChangeIDReorderAndLegacy(t *testing.T) {
	prs := map[string]prRecord{
		"topic-original": mkRec("topic-original", 1, &Manifest{ChangeID: testChangeIDA}),
		"topic-22222222": mkRec("topic-22222222", 2, nil),
	}
	commits := []Commit{
		{SHA: "new second SHA", Title: "rewritten second", ChangeID: testChangeIDB},
		{SHA: "new first SHA", Title: "rewritten first", ChangeID: testChangeIDA},
	}
	stack, err := reconcileByChangeID(commits, "topic", "main", prs)
	if err != nil {
		t.Fatal(err)
	}
	if stack.identity != IdentityChangeID || len(stack.Orphans) != 0 {
		t.Fatalf("unexpected stack: %+v", stack)
	}
	if e := stack.Entries[0]; e.PR.Number != 2 || e.MatchReason != MatchBranchName || e.BaseBranch != "main" || e.Flagged {
		t.Fatalf("legacy ID match: %+v", e)
	}
	if e := stack.Entries[1]; e.PR.Number != 1 || e.MatchReason != MatchChangeID || e.BaseBranch != "topic-22222222" || e.Flagged {
		t.Fatalf("full ID match after reorder: %+v", e)
	}
}

func TestReconcileByChangeIDRejectsAmbiguity(t *testing.T) {
	prs := map[string]prRecord{
		"topic-one": mkRec("topic-one", 1, &Manifest{ChangeID: testChangeIDA}),
		"topic-two": mkRec("topic-two", 2, &Manifest{ChangeID: testChangeIDA}),
	}
	commits := []Commit{{ChangeID: testChangeIDA}}
	if _, err := reconcileByChangeID(commits, "topic", "main", prs); !errors.Is(err, ErrDuplicateChangeID) {
		t.Fatalf("ambiguous PRs accepted: %v", err)
	}
	closed := prs["topic-two"]
	closed.PR.State = PRStateClosed
	prs["topic-two"] = closed
	stack, err := reconcileByChangeID(commits, "topic", "main", prs)
	if err != nil || stack.Entries[0].PR.Number != 1 {
		t.Fatalf("closed duplicate should not compete with open PR: %+v, %v", stack, err)
	}
}

func TestReconcileByChangeIDRejectsShortIDCollision(t *testing.T) {
	other := "I1111111122222222222222222222222222222222"
	commits := []Commit{{ChangeID: testChangeIDA}, {ChangeID: other}}
	if _, err := reconcileByChangeID(commits, "topic", "main", nil); err == nil {
		t.Fatal("short-ID branch collision accepted")
	}
	prs := map[string]prRecord{
		"topic-11111111": mkRec("topic-11111111", 1, &Manifest{ChangeID: other}),
	}
	if _, err := reconcileByChangeID(commits[:1], "topic", "main", prs); err == nil {
		t.Fatal("branch belonging to another full Change-Id accepted")
	}
}

func TestStrictWritesRevalidateBeforeCommands(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "commands")
	t.Setenv("COMMAND_LOG", log)
	for _, name := range []string{"git", "gh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho invoked >> \"$COMMAND_LOG\"\nexit 1\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, dry := range []bool{false, true} {
		stack, err := reconcileByChangeID([]Commit{{SHA: "aaaaaaaa", ChangeID: testChangeIDA}}, "topic", "main", nil)
		if err != nil {
			t.Fatal(err)
		}
		stack.Entries[0].Commit.ChangeID = ""
		if _, err := stack.Sync(SyncOptions{DryRun: dry}); !errors.Is(err, ErrMissingChangeID) {
			t.Fatalf("sync did not revalidate: %v", err)
		}
		if _, err := stack.Clean(CleanOptions{DryRun: dry}); !errors.Is(err, ErrMissingChangeID) {
			t.Fatalf("clean did not revalidate: %v", err)
		}
		if err := stack.Checkout(1); !errors.Is(err, ErrMissingChangeID) {
			t.Fatalf("checkout did not revalidate: %v", err)
		}
		if err := stack.Link(1, "topic-other"); !errors.Is(err, ErrMissingChangeID) {
			t.Fatalf("link did not revalidate: %v", err)
		}
		stack.Entries[0].Commit.ChangeID = testChangeIDA
		if err := stack.Link(1, "topic-other"); err == nil || !strings.Contains(err.Error(), "IdentityMatching") {
			t.Fatalf("strict mode allowed manual rebinding: %v", err)
		}
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("strict preflight ran commands: %s, %v", data, err)
	}
}

func TestLoadDefaultsToChangeIDWithMatchingOptIn(t *testing.T) {
	initTestRepo(t)
	testGit(t, "commit", "--allow-empty", "-m", "base")
	base := testGit(t, "rev-parse", "HEAD")
	testGit(t, "checkout", "-b", "topic")
	commitFile(t, "change without trailer", "implementation\n", false)
	testGit(t, "remote", "add", "origin", "https://github.com/example/ex.git")
	testGit(t, "update-ref", "refs/remotes/origin/main", base)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "gh.log")
	t.Setenv("REAL_TEST_GIT", realGit)
	t.Setenv("GH_TEST_LOG", log)
	// Keep repository discovery real, but suppress network access in fetch.
	gitScript := "#!/bin/sh\nif [ \"$1\" = fetch ]; then exit 0; fi\nexec \"$REAL_TEST_GIT\" \"$@\"\n"
	ghScript := "#!/bin/sh\necho invoked >> \"$GH_TEST_LOG\"\nprintf '[]\\n'\n"
	for name, script := range map[string]string{"git": gitScript, "gh": ghScript} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := Load(Options{}); !errors.Is(err, ErrMissingChangeID) {
		t.Fatalf("default library mode accepted missing trailer: %v", err)
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("default-mode validation queried PRs: %s, %v", data, err)
	}
	stack, err := Load(Options{Identity: IdentityMatching})
	if err != nil || stack.identity != IdentityMatching || len(stack.Entries) != 1 {
		t.Fatalf("explicit matching mode = %+v, %v", stack, err)
	}
	testGit(t, "commit", "--amend", "-m", "change with trailer\n\nChange-Id: "+testChangeIDA)
	stack, err = Load(Options{})
	if err != nil || stack.identity != IdentityChangeID || stack.Entries[0].Commit.ChangeID != testChangeIDA {
		t.Fatalf("default mode with valid trailer = %+v, %v", stack, err)
	}
}

func TestStrictSyncAllowsExplicitNewIdentityAlongsideOrphan(t *testing.T) {
	initTestRepo(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nif [ \"$1\" = api ]; then echo '[]'; exit 0; fi\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prs := map[string]prRecord{"topic-old": mkRec("topic-old", 1, &Manifest{ChangeID: testChangeIDB})}
	stack, err := reconcileByChangeID([]Commit{{ChangeID: testChangeIDA}}, "topic", "main", prs)
	if err != nil {
		t.Fatal(err)
	}
	stack.repo = "github.com/example/ex"
	report, err := stack.Sync(SyncOptions{DryRun: true})
	if err != nil || report.Entries[0].Action != ActionPRCreated || len(report.Orphans) != 1 {
		t.Fatalf("strict mode confused explicit new identity with lost mapping: %+v, %v", report, err)
	}
}
