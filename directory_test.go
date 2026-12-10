package prstack

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type directoryFixture struct {
	dir, remote, prefix, github, sha string
	number                           int
	runner                           commandRunner
	prs                              []prJSON
}

func newDirectoryFixture(t *testing.T, name, changeID string, number int, existing bool) directoryFixture {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "repo "+name)
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	f := directoryFixture{
		dir: dir, remote: filepath.Join(root, "remote.git"), prefix: "stack-" + name,
		github: "github.com/" + name + "/project", number: number, runner: commandRunner{dir: dir},
	}
	git := func(args ...string) string {
		t.Helper()
		r := f.runner.git(args...)
		if r.Code != 0 {
			t.Fatalf("git in %s %v: %s", f.dir, args, r.Stderr)
		}
		return r.Stdout
	}
	git("init", "-b", "main")
	for key, value := range map[string]string{
		"user.name": "Test", "user.email": "test@example.com", "commit.gpgSign": "false",
		"prstack.prefix": f.prefix, "prstack.base": "main", "prstack.remote": "origin",
		"prstack.draft": "false", "test.github-repo": f.github, "test.pr-number": fmt.Sprint(number),
	} {
		git("config", key, value)
	}
	git("commit", "--allow-empty", "-m", "base")
	git("branch", f.prefix+"-closed")
	git("init", "--bare", f.remote)
	git("remote", "add", "origin", f.remote)
	git("push", "origin", "main", f.prefix+"-closed")
	git("checkout", "-b", "topic-"+name)
	if err := os.WriteFile(filepath.Join(dir, "change.txt"), []byte(name+" implementation\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "change.txt")
	git("commit", "-m", name+" change\n\nChange-Id: "+changeID)
	f.sha = git("rev-parse", "HEAD")
	f.prs = []prJSON{{Number: number + 90, HeadRefName: f.prefix + "-closed", State: PRStateClosed}}
	if existing {
		branch := f.prefix + "-original"
		git("branch", branch)
		git("push", "origin", branch)
		man := Manifest{Stack: f.prefix, Branch: branch, ChangeID: changeID, CommitSHA: f.sha}
		f.prs = append(f.prs, prJSON{
			Number: number, HeadRefName: branch, BaseRefName: "main", State: PRStateOpen,
			Body: man.Serialize(),
		})
	}
	f.writePRs(t)
	return f
}

func (f directoryFixture) writePRs(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(f.prs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, ".test-prs.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func installDirectoryCommands(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_TEST_GIT", realGit)
	bin := t.TempDir()
	// Real local repositories and remotes handle all Git operations. Only
	// remote URL discovery is replaced to supply a GitHub repository name.
	gitScript := `#!/bin/sh
if [ "$1 $2 $3" = 'remote get-url --push' ]; then
  repo=$("$REAL_TEST_GIT" config --local test.github-repo) || exit 1
  printf 'https://%s.git\n' "$repo"
  exit 0
fi
exec "$REAL_TEST_GIT" "$@"
`
	ghScript := `#!/bin/sh
expected=$("$REAL_TEST_GIT" config --local test.github-repo) || exit 1
printf '%s\n' "$*" >> .test-gh.log
if [ "$1" = api ]; then
  host=
  method=GET
  path=
  prev=
  for arg do
    case "$prev" in
      --hostname) host=$arg ;;
      -X) method=$arg ;;
    esac
    prev=$arg
    path=$arg
  done
  owner_repo=$(printf '%s' "$path" | sed -n 's|^repos/\([^/]*/[^/?]*\)/.*|\1|p')
  if [ "$host/$owner_repo" != "$expected" ]; then
    echo "wrong repository: $host/$owner_repo, expected $expected" >&2
    exit 1
  fi
  case "$method:$path" in
    GET:*/stacks\?*) printf '[]\n' ;;
    POST:*/stacks) cat >/dev/null; printf '{"id":1,"number":1,"open":true,"base":{"ref":"main"},"pull_requests":[]}\n' ;;
    POST:*/stacks/*/add) cat >/dev/null; printf '{"id":1,"number":1,"open":true,"base":{"ref":"main"},"pull_requests":[]}\n' ;;
    POST:*/stacks/*/unstack) ;;
    *) exit 1 ;;
  esac
  exit 0
fi
repo=
prev=
for arg do
  if [ "$prev" = --repo ]; then repo=$arg; fi
  prev=$arg
done
if [ "$repo" != "$expected" ]; then
  echo "wrong repository: $repo, expected $expected" >&2
  exit 1
fi
case "$2" in
  list) cat .test-prs.json ;;
  create)
    number=$("$REAL_TEST_GIT" config --local test.pr-number) || exit 1
    cat > ".test-body-$number"
    printf 'https://%s/pull/%s\n' "$repo" "$number" ;;
  edit) cat > ".test-body-$3" ;;
  view) ;;
  *) exit 1 ;;
esac
`
	for name, script := range map[string]string{"git": gitScript, "gh": ghScript} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func checkDirectorySync(stack *Stack) error {
	report, err := stack.Sync(SyncOptions{})
	if err != nil {
		return err
	}
	for _, e := range report.Entries {
		if e.Err != nil {
			return e.Err
		}
	}
	return nil
}

func TestExplicitDirectoriesIsolateConcurrentStacks(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	a := newDirectoryFixture(t, "alpha", testChangeIDA, 101, false)
	b := newDirectoryFixture(t, "beta", testChangeIDB, 201, true)
	installDirectoryCommands(t)
	type result struct {
		stack *Stack
		err   error
	}
	results := make(chan result, 2)
	for _, opts := range []Options{{Dir: a.dir}, {Dir: b.dir, Identity: IdentityMatching}} {
		go func() {
			stack, err := Load(opts)
			if err == nil {
				err = checkDirectorySync(stack)
			}
			results <- result{stack, err}
		}()
	}
	stacks := make(map[string]*Stack)
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Errorf("load/sync: %v", r.err)
			continue
		}
		stacks[r.stack.Prefix] = r.stack
	}
	if t.Failed() {
		t.FailNow()
	}
	for _, f := range []directoryFixture{a, b} {
		stack := stacks[f.prefix]
		if stack == nil || stack.commands.dir != f.dir || stack.Draft || stack.repo != f.github {
			t.Fatalf("wrong repository configuration for %s: %+v", f.dir, stack)
		}
		if e := stack.Entries[0]; e.Commit.SHA != f.sha || e.PR.Number != f.number {
			t.Fatalf("cross-repository commit/PR mapping: %+v", e)
		}
		got := f.runner.git("--git-dir="+f.remote, "rev-parse", "refs/heads/"+stack.Entries[0].Branch)
		if got.Code != 0 || got.Stdout != f.sha {
			t.Fatalf("wrong remote updated: %+v", got)
		}
		prs, err := ListPRsIn(f.dir, f.prefix)
		if err != nil || len(prs) != len(f.prs) {
			t.Fatalf("ListPRsIn(%s) = %+v, %v", f.dir, prs, err)
		}
	}

	// Link reads and edits the selected worktree's PRs, then pushes there.
	b.prs = append(b.prs, prJSON{Number: 202, HeadRefName: b.prefix + "-relinked", State: PRStateOpen})
	b.writePRs(t)
	if err := stacks[b.prefix].Link(1, b.prefix+"-relinked"); err != nil {
		t.Fatal(err)
	}
	if err := checkDirectorySync(stacks[b.prefix]); err != nil {
		t.Fatal(err)
	}
	for _, f := range []directoryFixture{a, b} {
		report, err := stacks[f.prefix].Clean(CleanOptions{})
		if err != nil || len(report.Removed) != 1 || report.Removed[0].Err != nil {
			t.Fatalf("Clean(%s) = %+v, %v", f.dir, report, err)
		}
		if f.runner.localBranchExists(f.prefix+"-closed") || f.runner.remoteBranchExists("origin", f.prefix+"-closed") {
			t.Fatalf("clean missed branches in %s", f.dir)
		}
	}
	if err := stacks[a.prefix].Checkout(1); err != nil {
		t.Fatal(err)
	}
	if got := a.runner.git("branch", "--show-current"); got.Stdout != stacks[a.prefix].Entries[0].Branch {
		t.Fatalf("checkout used wrong worktree: %+v", got)
	}
	if err := stacks[a.prefix].Open(1); err != nil {
		t.Fatal(err)
	}
	after, err := os.Getwd()
	if err != nil || after != cwd {
		t.Fatalf("process working directory changed from %s to %s: %v", cwd, after, err)
	}
}

func TestLoadCapturesDirectory(t *testing.T) {
	for _, kind := range []string{"absolute", "relative", "default"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			f := newDirectoryFixture(t, kind, testChangeIDA, 101, false)
			installDirectoryCommands(t)
			dir := f.dir
			switch kind {
			case "relative":
				t.Chdir(t.TempDir())
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				dir, err = filepath.Rel(cwd, f.dir)
				if err != nil {
					t.Fatal(err)
				}
			case "default":
				t.Chdir(f.dir)
				dir = ""
			}
			stack, err := Load(Options{Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			if err := checkDirectorySync(stack); err != nil {
				t.Fatalf("stack depended on caller's later cwd: %v", err)
			}
			if stack.commands.dir != f.dir {
				t.Fatalf("captured directory = %s, want %s", stack.commands.dir, f.dir)
			}
		})
	}
}

func TestAmendHistoryUsesExplicitDirectory(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			f := newDirectoryFixture(t, "history", testChangeIDA, 101, true)
			runner := f.runner
			if linked {
				path := filepath.Join(t.TempDir(), "linked worktree")
				if r := runner.git("worktree", "add", "-b", "linked", path); r.Code != 0 {
					t.Fatal(r.Stderr)
				}
				runner = commandRunner{dir: path}
			}
			if err := os.WriteFile(filepath.Join(runner.dir, "change.txt"), []byte("rewritten implementation\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if r := runner.git("commit", "-am", "rewritten title", "--amend"); r.Code != 0 {
				t.Fatal(r.Stderr)
			}
			sha, err := runner.gitOutErr("rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			got := priorCommits(sha, runner.amendHistory())
			if len(got) != 1 || got[0] != f.sha {
				t.Fatalf("amend history read outside selected directory: %v", got)
			}
		})
	}
}

func TestInvalidDirectoryReturnsError(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{file, filepath.Join(root, "missing"), root} {
		if _, err := Load(Options{Dir: dir}); err == nil || !strings.Contains(err.Error(), "directory") && !strings.Contains(err.Error(), "git repository") {
			t.Fatalf("Load(%s) should report an actionable directory error, got %v", dir, err)
		}
		if _, err := ListPRsIn(dir, "topic"); err == nil {
			t.Fatalf("ListPRsIn(%s) accepted invalid directory", dir)
		}
	}
}
