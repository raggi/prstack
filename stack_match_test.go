package prstack

import "testing"

func TestReconcileSingletonStack(t *testing.T) {
	for _, state := range []string{PRStateOpen, PRStateDraft} {
		for _, legacy := range []bool{false, true} {
			man := &Manifest{Stack: "topic", Title: "old title", PatchID: "old patch", CommitSHA: "old SHA"}
			if legacy {
				man = nil
			}
			original := mkRec("topic-original", 22480, man)
			original.PR.State = state
			closed := mkRec("topic-closed", 22479, nil)
			closed.PR.State = PRStateClosed
			prs := map[string]prRecord{"topic-original": original, "topic-closed": closed}
			commits := []Commit{{SHA: "new SHA", Title: "new title", PatchID: "new patch"}}
			stack := reconcile(commits, "topic", "main", prs, nil)
			e := stack.Entries[0]
			if e.MatchReason != MatchStack || e.PR.Number != 22480 || e.Branch != "topic-original" || e.BaseBranch != "main" || e.Flagged {
				t.Fatalf("state=%s legacy=%v: lost singleton mapping: %+v", state, legacy, e)
			}
			if len(stack.Orphans) != 1 || stack.Orphans[0].PR.Number != 22479 {
				t.Fatalf("closed PR not preserved as orphan: %+v", stack.Orphans)
			}
		}
	}
}

func TestReconcileSingletonStackBoundaries(t *testing.T) {
	for _, scenario := range []string{"two commits", "two open PRs", "different stack", "different base", "different Change-Id", "closed PR"} {
		t.Run(scenario, func(t *testing.T) {
			original := mkRec("topic-original", 22480, &Manifest{Stack: "topic", Title: "old title", PatchID: "old patch"})
			prs := map[string]prRecord{}
			commits := []Commit{{SHA: "new SHA", Title: "new title", PatchID: "new patch"}}
			switch scenario {
			case "two commits":
				commits = append(commits, Commit{SHA: "other SHA", Title: "other title", PatchID: "other patch"})
			case "two open PRs":
				prs["topic-other"] = mkRec("topic-other", 22481, nil)
			case "different stack":
				original.Man.Stack = "topic-other"
			case "different base":
				original.PR.BaseRefName = "topic-other"
			case "different Change-Id":
				original.Man.ChangeID = "I1111111111111111111111111111111111111111"
				commits[0].ChangeID = "I2222222222222222222222222222222222222222"
			case "closed PR":
				original.PR.State = PRStateClosed
			}
			prs["topic-original"] = original
			stack := reconcile(commits, "topic", "main", prs, nil)
			for _, e := range stack.Entries {
				if e.MatchReason != MatchNew || e.PR.Number != 0 {
					t.Fatalf("inferred singleton identity for %s: %+v", scenario, e)
				}
			}
			if len(stack.Orphans) != len(prs) {
				t.Fatalf("lost unmatched PRs: %+v", stack.Orphans)
			}
		})
	}
}
