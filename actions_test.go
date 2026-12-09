package prstack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinkRepairsStackBeforeSync(t *testing.T) {
	initTestRepo(t)
	bin := t.TempDir()
	bodyPath := filepath.Join(bin, "body")
	t.Setenv("GH_TEST_BODY", bodyPath)
	script := `#!/bin/sh
if [ "$1" = api ]; then
  echo '[]'
  exit 0
fi
case "$2" in
  list) echo '[{"number":22480,"state":"OPEN","headRefName":"topic-original","body":"old PR body"}]' ;;
  edit) cat > "$GH_TEST_BODY" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stack := &Stack{
		identity: IdentityMatching,
		Prefix:   "topic", Remote: "origin", repo: "github.com/example/ex",
		Entries: []StackEntry{
			{Idx: 1, Branch: "topic-new", BaseBranch: "main", Commit: Commit{SHA: strings.Repeat("a", 40), Title: "new title", PatchID: "new patch"}},
			{Idx: 2, Branch: "topic-next", BaseBranch: "topic-new"},
		},
		Orphans: []Orphan{{Branch: "topic-original", PR: PRInfo{Number: 22480, State: PRStateOpen}}},
	}
	if err := stack.Link(1, "topic-original"); err != nil {
		t.Fatal(err)
	}
	if len(stack.Orphans) != 0 || stack.Entries[1].BaseBranch != "topic-original" || stack.Entries[0].PR.Number != 22480 {
		t.Fatalf("link left inconsistent stack: %+v", stack)
	}
	data, err := os.ReadFile(bodyPath)
	if err != nil {
		t.Fatal(err)
	}
	man, ok := ParseManifest(string(data))
	if !ok || man.CommitSHA != stack.Entries[0].Commit.SHA || StripManifest(string(data)) != "old PR body" {
		t.Fatalf("link did not preserve body and persist identity: %s", data)
	}
	if _, err := stack.Sync(SyncOptions{DryRun: true}); err != nil {
		t.Fatalf("sync after link: %v", err)
	}
}

func TestReconcileRecoveryAfterClosingDuplicate(t *testing.T) {
	const sha = "d7f26f8d1000000000000000000000000000000000"
	original := mkRec("topic-36c5e394", 22480, &Manifest{PatchID: "same patch", CommitSHA: sha})
	duplicate := mkRec("topic-d7f26f8d", 22481, &Manifest{PatchID: "same patch", CommitSHA: sha})
	duplicate.PR.State = PRStateClosed
	prs := map[string]prRecord{"topic-36c5e394": original, "topic-d7f26f8d": duplicate}
	stack := reconcile([]Commit{{SHA: sha, PatchID: "same patch"}}, "topic", "main", prs, nil)
	if stack.Entries[0].PR.Number != 22480 || len(stack.Orphans) != 1 || stack.Orphans[0].PR.Number != 22481 {
		t.Fatalf("closed duplicate stole original PR mapping: %+v", stack)
	}
}
