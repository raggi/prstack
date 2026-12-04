package prstack

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripChangeIDFromMessage(t *testing.T) {
	id := "I1111111111111111111111111111111111111111"
	tests := []struct {
		name    string
		in      string
		want    string
		changed bool
	}{
		{
			name:    "subject and Change-Id only",
			in:      "feat: add widget\n\nChange-Id: " + id + "\n",
			want:    "feat: add widget\n",
			changed: true,
		},
		{
			name:    "subject body and Change-Id",
			in:      "feat: add widget\n\nDetailed explanation.\n\nChange-Id: " + id + "\n",
			want:    "feat: add widget\n\nDetailed explanation.\n",
			changed: true,
		},
		{
			name:    "preserves other trailers before Change-Id",
			in:      "feat: add widget\n\nSigned-off-by: Alice <a@example.com>\nChange-Id: " + id + "\n",
			want:    "feat: add widget\n\nSigned-off-by: Alice <a@example.com>\n",
			changed: true,
		},
		{
			name:    "preserves other trailers after Change-Id",
			in:      "feat: add widget\n\nChange-Id: " + id + "\nSigned-off-by: Alice <a@example.com>\n",
			want:    "feat: add widget\n\nSigned-off-by: Alice <a@example.com>\n",
			changed: true,
		},
		{
			name:    "no Change-Id unchanged",
			in:      "feat: plain commit\n\nBody text.\n",
			want:    "feat: plain commit\n\nBody text.\n",
			changed: false,
		},
		{
			name:    "CRLF line endings",
			in:      "feat: crlf\r\n\r\nChange-Id: " + id + "\r\n",
			want:    "feat: crlf\n",
			changed: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := stripChangeIDFromMessage(tc.in)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStripChangeIDConfigAndOverride(t *testing.T) {
	installDirectoryCommands(t)
	f := newDirectoryFixture(t, "cfg", "I1111111111111111111111111111111111111111", 10, false)

	// Default is false.
	s, err := Load(Options{Dir: f.dir})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if s.StripChangeID {
		t.Fatalf("default StripChangeID = true, want false")
	}

	// Set via per-repo git config `prstack.push.strip-commit-id`.
	if r := f.runner.git("config", "prstack.push.strip-commit-id", "true"); r.Code != 0 {
		t.Fatalf("git config: %s", r.Stderr)
	}
	s, err = Load(Options{Dir: f.dir})
	if err != nil {
		t.Fatalf("Load config=true: %v", err)
	}
	if !s.StripChangeID {
		t.Fatalf("config=true StripChangeID = false, want true")
	}

	// Explicit false option overrides git config.
	no := false
	s, err = Load(Options{Dir: f.dir, StripChangeID: &no})
	if err != nil {
		t.Fatalf("Load override=false: %v", err)
	}
	if s.StripChangeID {
		t.Fatalf("override=false StripChangeID = true, want false")
	}
}

func TestSyncStripChangeIDMultiCommitChainAndDeterminism(t *testing.T) {
	installDirectoryCommands(t)
	id1 := "I1111111111111111111111111111111111111111"
	id2 := "I2222222222222222222222222222222222222222"
	id3 := "I3333333333333333333333333333333333333333"
	f := newDirectoryFixture(t, "strip", id1, 20, false)

	git := func(args ...string) string {
		t.Helper()
		r := f.runner.git(args...)
		if r.Code != 0 {
			t.Fatalf("git %v: %s", args, r.Stderr)
		}
		return r.Stdout
	}
	forkSHA := git("rev-parse", "main")
	git("config", "prstack.push.strip-commit-id", "true")

	// Add two more commits to build a 3-commit stack.
	if err := os.WriteFile(filepath.Join(f.dir, "two.txt"), []byte("two\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "two.txt")
	git("commit", "-m", "second patch\n\nKeeps other trailers.\n\nSigned-off-by: Dev <dev@example.com>\nChange-Id: "+id2)

	if err := os.WriteFile(filepath.Join(f.dir, "three.txt"), []byte("three\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "three.txt")
	git("commit", "-m", "third patch\n\nChange-Id: "+id3)

	localBefore := git("rev-parse", "HEAD")

	stack, err := Load(Options{Dir: f.dir})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !stack.StripChangeID {
		t.Fatalf("expected StripChangeID=true from git config")
	}
	if len(stack.Entries) != 3 {
		t.Fatalf("len(Entries) = %d, want 3", len(stack.Entries))
	}

	// DryRun must log strip Change-Id and make no remote pushes.
	var dryLogs []string
	dryReport, err := stack.Sync(SyncOptions{
		DryRun: true,
		Log:    func(format string, args ...any) { dryLogs = append(dryLogs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("DryRun Sync: %v", err)
	}
	if len(dryReport.Entries) != 3 {
		t.Fatalf("dryReport entries = %d, want 3", len(dryReport.Entries))
	}
	joinedDry := strings.Join(dryLogs, "\n")
	if !strings.Contains(joinedDry, "strip Change-Id") {
		t.Fatalf("expected dry-run log to mention strip Change-Id:\n%s", joinedDry)
	}
	// Verify DryRun pushed no remote stack branches.
	remoteRunner := commandRunner{dir: f.remote}
	for _, e := range dryReport.Entries {
		if r := remoteRunner.git("rev-parse", "--verify", "refs/heads/"+e.Branch); r.Code == 0 {
			t.Fatalf("DryRun pushed remote branch %s", e.Branch)
		}
	}

	// Real Sync.
	var logs []string
	report1, err := stack.Sync(SyncOptions{
		Log: func(format string, args ...any) {
			logs = append(logs, format)
		},
	})
	if err != nil {
		t.Fatalf("Sync #1: %v", err)
	}
	if len(report1.Entries) != 3 {
		t.Fatalf("report1 entries = %d, want 3", len(report1.Entries))
	}

	// Local branch must remain completely untouched with Change-Ids intact.
	if got := git("rev-parse", "HEAD"); got != localBefore {
		t.Fatalf("local HEAD changed: got %s, want %s", got, localBefore)
	}
	if msg := git("show", "-s", "--format=%B", "HEAD"); !strings.Contains(msg, "Change-Id: "+id3) {
		t.Fatalf("local HEAD lost Change-Id:\n%s", msg)
	}

	// Verify remote branches exist, have stripped commit messages, match trees,
	// and form a clean linear chain anchored on forkSHA.
	wantParent := forkSHA
	for i, e := range report1.Entries {
		if e.Err != nil {
			t.Fatalf("entry %d failed: %v", i+1, e.Err)
		}
		if e.PushedSHA == "" || e.PushedSHA == e.Commit.SHA {
			t.Fatalf("entry %d expected rewritten PushedSHA, got pushed=%s local=%s", i+1, e.PushedSHA, e.Commit.SHA)
		}
		r := remoteRunner.git("rev-parse", "refs/heads/"+e.Branch)
		if r.Code != 0 {
			t.Fatalf("remote branch %s missing: %s", e.Branch, r.Stderr)
		}
		if r.Stdout != e.PushedSHA {
			t.Fatalf("remote %s = %s, want PushedSHA %s", e.Branch, r.Stdout, e.PushedSHA)
		}
		parent := remoteRunner.git("rev-parse", e.PushedSHA+"^")
		if parent.Code != 0 || parent.Stdout != wantParent {
			t.Fatalf("entry %d parent = %q (err=%s), want %s", i+1, parent.Stdout, parent.Stderr, wantParent)
		}
		wantParent = e.PushedSHA

		msg := remoteRunner.git("show", "-s", "--format=%B", e.PushedSHA).Stdout
		if strings.Contains(msg, "Change-Id:") {
			t.Fatalf("pushed commit %d still contains Change-Id:\n%s", i+1, msg)
		}
		if i == 1 && !strings.Contains(msg, "Signed-off-by: Dev <dev@example.com>") {
			t.Fatalf("pushed commit 2 lost Signed-off-by trailer:\n%s", msg)
		}

		// Tree hash must match local commit tree hash exactly.
		localTree := git("rev-parse", e.Commit.SHA+"^{tree}")
		pushedTree := remoteRunner.git("rev-parse", e.PushedSHA+"^{tree}").Stdout
		if pushedTree != localTree {
			t.Fatalf("entry %d tree mismatch: pushed=%s local=%s", i+1, pushedTree, localTree)
		}
	}

	// PR body manifest must still preserve the local Change-Id.
	bodyBytes, err := os.ReadFile(filepath.Join(f.dir, ".test-body-20"))
	if err != nil {
		t.Fatalf("read PR body: %v", err)
	}
	man, ok := ParseManifest(string(bodyBytes))
	if !ok {
		t.Fatalf("expected prstack manifest in PR body:\n%s", bodyBytes)
	}
	if man.ChangeID != id3 {
		// All three creations wrote to .test-body-20 in the fixture; last one is commit 3.
		t.Fatalf("manifest ChangeID = %q, want %q", man.ChangeID, id3)
	}

	// Running Sync a second time must compute identical deterministic PushedSHAs.
	report2, err := stack.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("Sync #2: %v", err)
	}
	for i := range report1.Entries {
		if report2.Entries[i].PushedSHA != report1.Entries[i].PushedSHA {
			t.Fatalf("entry %d non-deterministic PushedSHA: first=%s second=%s",
				i+1, report1.Entries[i].PushedSHA, report2.Entries[i].PushedSHA)
		}
	}
}
