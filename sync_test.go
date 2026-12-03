package prstack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncRefusesNewWithOpenOrphansBeforeCommands(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "commands")
	t.Setenv("COMMAND_LOG", log)
	for _, cmd := range []string{"git", "gh"} {
		if err := os.WriteFile(filepath.Join(bin, cmd), []byte("#!/bin/sh\necho invoked >> \"$COMMAND_LOG\"\nexit 1\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, state := range []string{PRStateOpen, PRStateDraft} {
		for _, dryRun := range []bool{false, true} {
			stack := &Stack{
				identity: IdentityMatching,
				Prefix:   "topic", Remote: "origin", repo: "github.com/example/ex",
				Entries: []StackEntry{
					{Idx: 1, Branch: "topic-matched", PR: PRInfo{Number: 1}},
					{Idx: 2, Branch: "topic-new", MatchReason: MatchNew},
				},
				Orphans: []Orphan{{Branch: "topic-original", PR: PRInfo{Number: 22480, State: state}}},
			}
			_, err := stack.Sync(SyncOptions{DryRun: dryRun})
			if err == nil || !strings.Contains(err.Error(), "22480") || !strings.Contains(err.Error(), "prstack link N BRANCH") {
				t.Fatalf("state=%s dryRun=%v: want actionable mapping error, got %v", state, dryRun, err)
			}
		}
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("preflight ran commands: %s, %v", data, err)
	}
}

func TestSyncAllowsNewWithOnlyClosedOrphans(t *testing.T) {
	initTestRepo(t)
	for _, state := range []string{PRStateClosed, PRStateMerged} {
		stack := &Stack{
			identity: IdentityMatching,
			Prefix:   "topic", Remote: "origin", repo: "github.com/example/ex",
			Entries: []StackEntry{{Idx: 1, Branch: "topic-new", MatchReason: MatchNew}},
			Orphans: []Orphan{{Branch: "topic-old", PR: PRInfo{Number: 1, State: state}}},
		}
		report, err := stack.Sync(SyncOptions{DryRun: true})
		if err != nil || report.Entries[0].Action != ActionPRCreated {
			t.Fatalf("state=%s: report=%+v err=%v", state, report, err)
		}
	}
}

func TestSyncRefusesDuplicateBranches(t *testing.T) {
	stack := &Stack{identity: IdentityMatching, Entries: []StackEntry{{Branch: "topic-same"}, {Branch: "topic-same"}}}
	if _, err := stack.Sync(SyncOptions{}); err == nil || !strings.Contains(err.Error(), "multiple commits") {
		t.Fatalf("want duplicate branch error, got %v", err)
	}
}

func TestReconcileReservesExactMatchesBeforeHeuristics(t *testing.T) {
	prs := map[string]prRecord{
		"topic-existing": mkRec("topic-existing", 1, &Manifest{Title: "same title", PatchID: "exact"}),
	}
	commits := []Commit{
		{SHA: "11111111", Title: "same title", PatchID: "new"},
		{SHA: "22222222", Title: "same title", PatchID: "exact"},
	}
	stack := reconcile(commits, "topic", "main", prs, nil)
	if stack.Entries[0].MatchReason != MatchNew || stack.Entries[1].MatchReason != MatchPatchID || stack.Entries[1].PR.Number != 1 {
		t.Fatalf("heuristic stole an exact match: %+v", stack.Entries)
	}
}

func TestReconcileAmbiguousTitles(t *testing.T) {
	for _, twoPRs := range []bool{true, false} {
		prs := map[string]prRecord{
			"topic-old-one": mkRec("topic-old-one", 1, &Manifest{Title: "same title"}),
		}
		commits := []Commit{{SHA: "11111111", Title: "same title"}}
		if twoPRs {
			prs["topic-old-two"] = mkRec("topic-old-two", 2, &Manifest{Title: "same title"})
		} else {
			commits = append(commits, Commit{SHA: "22222222", Title: "same title"})
		}
		stack := reconcile(commits, "topic", "main", prs, nil)
		for _, e := range stack.Entries {
			if e.PR.Number != 0 || e.MatchReason != MatchNew {
				t.Fatalf("guessed an ambiguous title match: %+v", e)
			}
		}
		if len(stack.Orphans) != len(prs) {
			t.Fatalf("ambiguous PRs not preserved as orphans: %+v", stack.Orphans)
		}
	}
}
