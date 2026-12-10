package prstack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBaseConfigPrecedenceAndRemoteHead(t *testing.T) {
	installDirectoryCommands(t)

	root := t.TempDir()
	globalCfg := filepath.Join(root, "global.gitconfig")
	if err := os.WriteFile(globalCfg, nil, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	wt := filepath.Join(root, "wt")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}

	r := commandRunner{dir: repo}
	git := func(runner commandRunner, args ...string) string {
		t.Helper()
		res := runner.git(args...)
		if res.Code != 0 {
			t.Fatalf("git in %s %v: %s", runner.dir, args, res.Stderr)
		}
		return res.Stdout
	}

	git(r, "init", "-b", "main")
	git(r, "config", "user.name", "Test")
	git(r, "config", "user.email", "test@example.com")
	git(r, "config", "commit.gpgSign", "false")
	git(r, "config", "extensions.worktreeConfig", "true")
	git(r, "config", "test.github-repo", "github.com/tailscale/wireguard-go")
	git(r, "config", "test.pr-number", "1")

	// Build history like wireguard-go: main -> tailscale -> release/v2 -> feature.
	git(r, "commit", "--allow-empty", "-m", "upstream main commit")
	git(r, "checkout", "-b", "tailscale")
	git(r, "commit", "--allow-empty", "-m", "tailscale fork commit\n\nChange-Id: I1111111111111111111111111111111111111111")
	git(r, "checkout", "-b", "release/v2")
	git(r, "commit", "--allow-empty", "-m", "release v2 commit\n\nChange-Id: I2222222222222222222222222222222222222222")

	git(r, "init", "--bare", remote)
	git(r, "remote", "add", "origin", remote)
	git(r, "push", "origin", "main", "tailscale", "release/v2")

	// Create a linked feature worktree based on release/v2.
	git(r, "worktree", "add", "-b", "raggi/bigendian", wt, "release/v2")
	wtRunner := commandRunner{dir: wt}
	git(wtRunner, "commit", "--allow-empty", "-m", "feature commit\n\nChange-Id: I3333333333333333333333333333333333333333")

	if err := os.WriteFile(filepath.Join(wt, ".test-prs.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. No prstack.base and no origin/HEAD -> falls back to "main" (sees all 3 commits).
	s, err := Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load fallback main: %v", err)
	}
	if s.Base != "main" || len(s.Entries) != 3 {
		t.Fatalf("fallback: base=%q entries=%d, want main and 3", s.Base, len(s.Entries))
	}

	// 2. refs/remotes/origin/HEAD -> tailscale is auto-detected (sees 2 commits).
	git(wtRunner, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/tailscale")
	s, err = Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load origin/HEAD: %v", err)
	}
	if s.Base != "tailscale" || len(s.Entries) != 2 {
		t.Fatalf("origin/HEAD: base=%q entries=%d, want tailscale and 2", s.Base, len(s.Entries))
	}

	// 3. Global git config overrides origin/HEAD.
	git(wtRunner, "config", "--global", "prstack.base", "release/v2")
	s, err = Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load global config: %v", err)
	}
	if s.Base != "release/v2" || len(s.Entries) != 1 {
		t.Fatalf("global config: base=%q entries=%d, want release/v2 and 1", s.Base, len(s.Entries))
	}

	// 4. Local git config overrides global config.
	git(wtRunner, "config", "--local", "prstack.base", "tailscale")
	s, err = Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load local config: %v", err)
	}
	if s.Base != "tailscale" || len(s.Entries) != 2 {
		t.Fatalf("local config: base=%q entries=%d, want tailscale and 2", s.Base, len(s.Entries))
	}

	// 5. Worktree git config overrides local config.
	git(wtRunner, "config", "--worktree", "prstack.base", "release/v2")
	s, err = Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load worktree config: %v", err)
	}
	if s.Base != "release/v2" || len(s.Entries) != 1 {
		t.Fatalf("worktree config: base=%q entries=%d, want release/v2 and 1", s.Base, len(s.Entries))
	}

	// 6. Explicit Options.Base overrides worktree/local/global config and origin/HEAD.
	s, err = Load(Options{Dir: wt, Base: "tailscale"})
	if err != nil {
		t.Fatalf("Load explicit Base: %v", err)
	}
	if s.Base != "tailscale" || len(s.Entries) != 2 {
		t.Fatalf("explicit Base: base=%q entries=%d, want tailscale and 2", s.Base, len(s.Entries))
	}

	// 7. Being checked out on the resolved custom base branch is rejected.
	git(r, "checkout", "tailscale")
	if err := os.WriteFile(filepath.Join(repo, ".test-prs.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{Dir: repo}); err == nil || !strings.Contains(err.Error(), "checkout a feature branch") {
		t.Fatalf("Load on base branch tailscale = %v, want feature-branch error", err)
	}
}

func TestDetectBaseFromBareCommonRepoWorktree(t *testing.T) {
	installDirectoryCommands(t)

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	bare := filepath.Join(root, "hub.git")
	wt := filepath.Join(root, "wt")
	if err := os.Mkdir(seed, 0755); err != nil {
		t.Fatal(err)
	}

	git := func(dir string, args ...string) string {
		t.Helper()
		res := (commandRunner{dir: dir}).git(args...)
		if res.Code != 0 {
			t.Fatalf("git in %s %v: %s", dir, args, res.Stderr)
		}
		return res.Stdout
	}

	// Seed a remote with main and tailscale (where tailscale is ahead of main).
	git(seed, "init", "-b", "main")
	git(seed, "config", "user.name", "Test")
	git(seed, "config", "user.email", "test@example.com")
	git(seed, "config", "commit.gpgSign", "false")
	git(seed, "commit", "--allow-empty", "-m", "main base")
	git(seed, "checkout", "-b", "tailscale")
	git(seed, "commit", "--allow-empty", "-m", "tailscale base\n\nChange-Id: I1111111111111111111111111111111111111111")
	git(seed, "init", "--bare", remote)
	git(seed, "remote", "add", "origin", remote)
	git(seed, "push", "origin", "main", "tailscale")

	// Set up a bare hub repo like ~/wf/repos/wireguard-go.git whose HEAD is tailscale
	// and without refs/remotes/origin/HEAD.
	git(root, "init", "--bare", bare)
	git(bare, "config", "remote.origin.url", remote)
	git(bare, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	git(bare, "config", "extensions.worktreeConfig", "true")
	git(bare, "config", "--worktree", "core.bare", "true")
	git(bare, "config", "--unset", "core.bare")
	git(bare, "config", "test.github-repo", "github.com/tailscale/wireguard-go")
	git(bare, "config", "test.pr-number", "1")
	git(bare, "fetch", "origin")
	git(bare, "branch", "main", "refs/remotes/origin/main")
	git(bare, "branch", "tailscale", "refs/remotes/origin/tailscale")
	git(bare, "symbolic-ref", "HEAD", "refs/heads/tailscale")

	// Add linked feature worktree on tailscale.
	git(bare, "worktree", "add", "-b", "raggi/bigendian", wt, "tailscale")
	git(wt, "config", "user.name", "Test")
	git(wt, "config", "user.email", "test@example.com")
	git(wt, "config", "commit.gpgSign", "false")
	git(wt, "commit", "--allow-empty", "-m", "my feature\n\nChange-Id: I2222222222222222222222222222222222222222")
	if err := os.WriteFile(filepath.Join(wt, ".test-prs.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	s, err := Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load bare-hub worktree: %v", err)
	}
	if s.Base != "tailscale" {
		t.Fatalf("Base = %q, want tailscale", s.Base)
	}
	if len(s.Entries) != 1 || s.Entries[0].Commit.Title != "my feature" {
		t.Fatalf("Entries = %+v, want 1 feature commit above tailscale", s.Entries)
	}

	// Worktree-scoped prstack.base overrides bare HEAD detection.
	git(wt, "config", "--worktree", "prstack.base", "main")
	s, err = Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load worktree prstack.base: %v", err)
	}
	if s.Base != "main" || len(s.Entries) != 2 {
		t.Fatalf("worktree override: base=%q entries=%d, want main and 2", s.Base, len(s.Entries))
	}
}

func TestDetectBaseIgnoresNonBareMainWorktreeHead(t *testing.T) {
	installDirectoryCommands(t)

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	wt := filepath.Join(root, "wt")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}

	git := func(dir string, args ...string) string {
		t.Helper()
		res := (commandRunner{dir: dir}).git(args...)
		if res.Code != 0 {
			t.Fatalf("git in %s %v: %s", dir, args, res.Stderr)
		}
		return res.Stdout
	}

	git(repo, "init", "-b", "main")
	git(repo, "config", "user.name", "Test")
	git(repo, "config", "user.email", "test@example.com")
	git(repo, "config", "commit.gpgSign", "false")
	git(repo, "config", "test.github-repo", "github.com/example/repo")
	git(repo, "config", "test.pr-number", "1")
	git(repo, "commit", "--allow-empty", "-m", "main base")
	git(repo, "init", "--bare", remote)
	git(repo, "remote", "add", "origin", remote)
	git(repo, "push", "origin", "main")

	// Main worktree checks out some unrelated feature branch; linked worktree
	// must NOT treat that checked-out branch as the default base.
	git(repo, "checkout", "-b", "unrelated-feature")
	git(repo, "worktree", "add", "-b", "my-topic", wt, "main")
	git(wt, "commit", "--allow-empty", "-m", "topic commit\n\nChange-Id: I1111111111111111111111111111111111111111")
	if err := os.WriteFile(filepath.Join(wt, ".test-prs.json"), []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	s, err := Load(Options{Dir: wt})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Base != "main" {
		t.Fatalf("Base = %q, want main", s.Base)
	}
}
