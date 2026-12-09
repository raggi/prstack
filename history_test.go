package prstack

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitFile(t *testing.T, title, contents string, amend bool) string {
	t.Helper()
	if err := os.WriteFile("change.txt", []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	testGit(t, "add", "change.txt")
	args := []string{"commit", "-m", title}
	if amend {
		args = append(args, "--amend")
	}
	testGit(t, args...)
	return testGit(t, "rev-parse", "HEAD")
}

func TestReconcileAmendHistory(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "manifest SHA"
		if legacy {
			name = "legacy manifest"
		}
		t.Run(name, func(t *testing.T) {
			initTestRepo(t)
			testGit(t, "commit", "--allow-empty", "-m", "base")
			base := testGit(t, "rev-parse", "HEAD")
			testGit(t, "checkout", "-b", "topic")
			old := commitFile(t, "adopt unattached interfaces", "first diff\n", false)
			branch := "topic-" + shortSHA(old)
			man := &Manifest{Title: "adopt unattached interfaces", PatchID: (commandRunner{}).patchIDOf(old), CommitSHA: old}
			if legacy {
				man.CommitSHA = ""
			}
			prs := map[string]prRecord{branch: mkRec(branch, 22480, man)}
			commitFile(t, "intermediate title", "second diff\n", true)
			commitFile(t, "reclaim orphaned interfaces", "third diff\n", true)
			commits, err := (commandRunner{}).commitsSince(base)
			if err != nil {
				t.Fatal(err)
			}
			stack := reconcile(commits, "topic", "main", prs, (commandRunner{}).amendHistory())
			e := stack.Entries[0]
			if e.PR.Number != 22480 || e.Branch != branch || e.MatchReason != MatchHistory || e.Flagged || len(stack.Orphans) != 0 {
				t.Fatalf("amended commit lost its PR: %+v, orphans=%+v", e, stack.Orphans)
			}
			// The working branch still identifies this singleton stack
			// after all rewrite history has expired.
			testGit(t, "reflog", "expire", "--expire=now", "--all")
			stack = reconcile(commits, "topic", "main", prs, (commandRunner{}).amendHistory())
			if stack.Entries[0].MatchReason != MatchStack || stack.Entries[0].PR.Number != 22480 || len(stack.Orphans) != 0 {
				t.Fatalf("singleton stack lost its identity without history: %+v", stack)
			}
		})
	}
}

func TestAmendHistoryDoesNotMatchResetReplacement(t *testing.T) {
	initTestRepo(t)
	testGit(t, "commit", "--allow-empty", "-m", "base")
	base := testGit(t, "rev-parse", "HEAD")
	old := commitFile(t, "old change", "old\n", false)
	testGit(t, "reset", "--hard", base)
	newSHA := commitFile(t, "replacement", "new\n", false)
	if got := priorCommits(newSHA, (commandRunner{}).amendHistory()); len(got) != 0 {
		t.Fatalf("reset/replacement %s unexpectedly linked to %s: %v", newSHA, old, got)
	}
}

func TestAmendHistoryUsesRecordOldSHA(t *testing.T) {
	initTestRepo(t)
	path := testGit(t, "rev-parse", "--git-path", "logs/HEAD")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	old, newSHA, unrelated := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	data := unrelated + " " + unrelated + " Test <test@example.com> 1 +0000\tcommit: unrelated\n" +
		old + " " + newSHA + " Test <test@example.com> 2 +0000\tcommit (amend): renamed\n"
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	got := priorCommits(newSHA, (commandRunner{}).amendHistory())
	if len(got) != 1 || got[0] != old {
		t.Fatalf("amend predecessors = %v; want [%s]", got, old)
	}
}

func TestSyncRewrittenSingletonReusesPR(t *testing.T) {
	initTestRepo(t)
	testGit(t, "commit", "--allow-empty", "-m", "base")
	base := testGit(t, "rev-parse", "HEAD")
	testGit(t, "checkout", "-b", "topic")
	bare := filepath.Join(t.TempDir(), "remote.git")
	testGit(t, "init", "--bare", bare)
	testGit(t, "remote", "add", "origin", bare)

	bin := t.TempDir()
	state := filepath.Join(bin, "prs.json")
	log := filepath.Join(bin, "gh.log")
	body := filepath.Join(bin, "body")
	t.Setenv("GH_TEST_STATE", state)
	t.Setenv("GH_TEST_LOG", log)
	t.Setenv("GH_TEST_BODY", body)
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$GH_TEST_LOG"
if [ "$1" = api ]; then
  echo '[]'
  exit 0
fi
case "$2" in
  list) cat "$GH_TEST_STATE" ;;
  create) cat > "$GH_TEST_BODY"; echo https://github.com/example/ex/pull/22480 ;;
  edit) cat > "$GH_TEST_BODY" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(state, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	old := commitFile(t, "adopt unattached Linux TUN interfaces", "old implementation\n", false)
	var originalBranch string
	for run := 0; run < 3; run++ {
		if run == 2 {
			commitFile(t, "reclaim orphaned TUN interfaces without recreating them", "new implementation\n", true)
			testGit(t, "reflog", "expire", "--expire=now", "--all")
		}
		commits, err := (commandRunner{}).commitsSince(base)
		if err != nil {
			t.Fatal(err)
		}
		stack, err := (commandRunner{}).buildStack(commits, "topic", "main", "github.com/example/ex", IdentityMatching)
		if err != nil {
			t.Fatal(err)
		}
		stack.Remote, stack.Draft = "origin", true
		if run == 2 && stack.Entries[0].MatchReason != MatchStack {
			t.Fatalf("rewrite without history did not use stack identity: %+v", stack.Entries[0])
		}
		if run == 0 {
			originalBranch = stack.Entries[0].Branch
		} else if e := stack.Entries[0]; e.PR.Number != 22480 || e.Branch != originalBranch {
			t.Fatalf("run %d lost mapping: %+v", run, e)
		}
		report, err := stack.Sync(SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		result := report.Entries[0]
		want := ActionPRUpdated
		if run == 0 {
			want = ActionPRCreated
		}
		if result.Err != nil || result.Action != want {
			t.Fatalf("run %d: %+v", run, result)
		}
		persisted, err := os.ReadFile(body)
		if err != nil {
			t.Fatal(err)
		}
		man, ok := ParseManifest(string(persisted))
		if !ok || man.CommitSHA != commits[0].SHA {
			t.Fatalf("run %d did not persist commit identity: %s", run, persisted)
		}
		pr := prJSON{Number: 22480, HeadRefName: originalBranch, BaseRefName: "main", State: PRStateOpen, Body: string(persisted)}
		data, err := json.Marshal([]prJSON{pr})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "pr create ") != 1 || strings.Count(string(data), "pr edit 22480 ") != 2 {
		t.Fatalf("unexpected PR operations:\n%s", data)
	}
	newSHA := testGit(t, "rev-parse", "HEAD")
	if newSHA == old {
		t.Fatal("commit was not amended")
	}
	out, err := (commandRunner{}).gitOutErr("--git-dir="+bare, "rev-parse", "refs/heads/"+originalBranch)
	if err != nil || out != newSHA {
		t.Fatalf("original remote branch = %s, %v; want %s", out, err, newSHA)
	}
	branches := testGit(t, "--git-dir="+bare, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if branches != "refs/heads/"+originalBranch {
		t.Fatalf("created duplicate branches: %s", branches)
	}
}

func TestAmendHistoryLinkedWorktree(t *testing.T) {
	initTestRepo(t)
	testGit(t, "commit", "--allow-empty", "-m", "base")
	path := filepath.Join(t.TempDir(), "worktree")
	testGit(t, "worktree", "add", "-b", "topic", path)
	t.Chdir(path)
	old := commitFile(t, "old title", "old diff\n", false)
	newSHA := commitFile(t, "new title", "new diff\n", true)
	prior := priorCommits(newSHA, (commandRunner{}).amendHistory())
	if len(prior) != 1 || prior[0] != old {
		t.Fatalf("linked worktree lost amend history: %v", prior)
	}
}
