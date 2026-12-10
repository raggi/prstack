# prstack

Stacked GitHub pull requests straight from a normal Git branch — one commit per PR, no local metadata database, and no special VCS workflow to learn.

## Why prstack?

Small, focused pull requests are faster and safer to review, yet managing a stack of dependent PRs on GitHub by hand is painful: juggling a branch per commit, cascading `git rebase --onto` after every review comment, and manually retargeting PR base branches whenever commits are reordered or bottom PRs merge.

`prstack` lets you work on a single feature branch using ordinary Git (`git commit`, `git commit --amend`, `git rebase -i`). Every commit between your upstream base and `HEAD` becomes its own branch and PR, chained base-to-head and kept in sync with a single command.

There is no local state file to corrupt or lose across machines: stack metadata lives in Git and in an invisible HTML comment inside each PR body.

## Quick start

Requires `git` and an authenticated GitHub CLI (`gh`).

```sh
go install github.com/raggi/prstack/cmd/prstack@latest
```

Work normally on a feature branch, one logical change per commit:

```sh
git checkout -b feat/auth
# ... commit 1: Add token parser
# ... commit 2: Wire middleware into HTTP server
```

Inspect what `prstack` sees, then sync:

```sh
$ prstack status

  working prefix : feat/auth
  base           : main

  [1] 9a1b2c3d  Add token parser
       feat/auth-9a1b2c3d  (no PR)
       match: new

  [2] 4e5f6a7b  Wire middleware into HTTP server
       feat/auth-4e5f6a7b  (no PR)
       match: new

$ prstack sync

[1/2] Add token parser [new]
  branch feat/auth-9a1b2c3d (create) → push origin
  ✓ pushed feat/auth-9a1b2c3d
  ✓ PR #101 created (draft)
    https://github.com/acme/app/pull/101

[2/2] Wire middleware into HTTP server [new]
  branch feat/auth-4e5f6a7b (create) → push origin
  ✓ pushed feat/auth-4e5f6a7b
  ✓ PR #102 created (draft)
    https://github.com/acme/app/pull/102

✓ GitHub stack #7 created (#101, #102)
  https://github.com/acme/app/stack/7

✓ Done.
```

From there, keep using standard Git:

- **Address review comments, reorder, or split commits** with `git rebase -i` / `git commit --amend`, then run `prstack sync`. Existing PRs are updated in place and retargeted automatically.
- **After bottom PRs merge on GitHub**, run `prstack sync`. `prstack` fetches upstream, cleanly rebases your local branch past the merged commits, and updates the remaining PRs.
- **Clean up merged or closed branches** locally and on the remote with `prstack clean`.

## Main features

- **Just Git**: work on one branch with standard commits and interactive rebases. `prstack` never rewrites your local commit messages.
- **Native GitHub PR stacks**: creates, extends, and maintains GitHub's native pull request stacks automatically (sending `-o pull.stacked` on force-pushes so GitHub preserves approvals on tree-same rebases), and degrades gracefully where the Stacks API is unavailable.
- **Auto-rebase past merged PRs**: when leading PRs in your stack merge, `sync` fetches the base branch and attempts a clean `git rebase --onto` before touching remotes—aborting cleanly with an actionable error if the tree is dirty or a rebase conflicts.
- **Works with or without `Change-Id` trailers**: matches commits across rebases and amends out of the box via PR-body manifests, `patch-id`, and reflog history, or strictly via Gerrit-style `Change-Id` trailers. Can also strip `Change-Id` trailers on push without altering local commits.
- **Safe by default**: new PRs are created as drafts, `--dry-run` previews every action, and `sync` refuses to open duplicate PRs if unmatched open PRs look like a lost mapping.
- **CLI and Go library**: `cmd/prstack` is a thin wrapper over `github.com/raggi/prstack`, built to embed into custom developer workflow tools.

---

## Commands

| Command | Description |
| --- | --- |
| `prstack status` | Show reconciled commits, PR states, base-branch drift, match reasons, and orphans. |
| `prstack sync [--dry-run]` | Push per-commit branches, create/update PRs, and reconcile the native GitHub stack. |
| `prstack checkout N` | Check out the local branch for 1-indexed stack entry `N`. |
| `prstack open N` | Open entry `N`'s pull request in the browser (`gh pr view --web`). |
| `prstack link N BRANCH` | Manually bind commit `N` to an existing stack PR/branch and persist the mapping. |
| `prstack clean [--dry-run]` | Delete local and remote branches for merged/closed stack PRs (leaves open orphans alone). |

Flags are accepted either before or after the command (for example, `prstack sync --dry-run`).

## Configuration

Every repository setting can be passed as a CLI flag or set via `git config` using standard Git precedence (`--worktree`, `--local`, `--global`, `--system`):

| Flag | Git config key | Default |
| --- | --- | --- |
| `--base BRANCH` | `prstack.base` | `refs/remotes/<remote>/HEAD`, bare common repo `HEAD`, or `main` |
| `--remote NAME` | `prstack.remote` | `origin` if present, else the first configured remote |
| `--prefix PFX` | `prstack.prefix` | Current checked-out branch name |
| `--draft` / `--no-draft` | `prstack.draft` | `true` (create new PRs as drafts) |
| `--strip-change-id` / `--no-strip-change-id` | `prstack.push.strip-commit-id` | `false` |
| `--github-stack` / `--no-github-stack` | `prstack.github-stack` | `true` |

Example: set a non-`main` base branch and strip `Change-Id` trailers on push for a repository:

```sh
git config prstack.base tailscale
git config prstack.push.strip-commit-id true
```

When `prstack.push.strip-commit-id` is enabled, `sync` constructs deterministic stripped commits in Git's object store (preserving author/committer metadata and timestamps) and pushes those to the remote branches, leaving your local branch and working tree untouched.

## How commit-to-PR matching works

On every `sync`, `prstack` appends a hidden HTML comment manifest (`<!-- prstack v1 ... -->`) to each PR body recording the stack prefix, branch, PR number, title, author, `Change-Id`, `patch-id`, and commit SHA. GitHub hides HTML comments when rendering Markdown, while `prstack` reads them back in a single `gh pr list` call.

The CLI matches local commits against existing `<prefix>-*` PRs in priority order, applying each rule across the whole stack before trying weaker ones (preferring open/draft PRs and requiring unique 1-to-1 matches):

1. **`change-id`** — exact match on a `Change-Id: I<40hex>` commit trailer.
2. **`patch-id`** — exact match via `git patch-id --stable` (survives clean rebases and reorders).
3. **`branch-name`** — exact match on derived branch names (`<prefix>-<8hex>`), adopting pre-manifest stacks.
4. **`history`** — exact commit SHA or local amend chain read from the worktree's `HEAD` reflog.
5. **`stack`** — singleton stack (one local commit and one open PR targeting the same stack base).
6. **`title`** — title + author heuristic (flagged with a warning in `status` and `sync` output).

If a heavily rewritten commit loses its mapping while an open PR in the stack is unmatched, `prstack sync` stops before creating a duplicate PR. Run `prstack link N BRANCH` to rebind the commit to the existing PR, or close intentionally dropped PRs first.

## Native GitHub PR stacks

With `--github-stack` enabled (the default), `prstack sync` discovers any existing GitHub stack containing your stack's open PRs before pushing or editing PRs:

- **In-place updates and top appends** keep the existing stack and append new PRs via `POST /stacks/{n}/add`.
- **Structural changes** (reordering, inserting, splitting, dropping a PR, or changing the base branch) unstack first—because GitHub rejects base-branch edits on stacked PRs—then push, retarget, and recreate the stack when at least two unmerged PRs remain.
- **Disabling stacks** (`--no-github-stack` or `git config prstack.github-stack false`) unstacks any existing stack for your PRs on the next `sync`.
- **Unsupported repositories/hosts** (HTTP 404 from the Stacks API) log a warning and continue with normal chained PRs.

## Using as a Go library

`github.com/raggi/prstack` exposes the full stack lifecycle without requiring process-wide `chdir` calls (`Options.Dir` captures an absolute repository path on `Load`):

```go
stack, err := prstack.Load(prstack.Options{
	Dir: "/path/to/repo",
	// Identity defaults to prstack.IdentityChangeID (strict Change-Id trailers,
	// no heuristics). Set prstack.IdentityMatching to enable the CLI's
	// no-Change-Id matching rules.
})
if err != nil {
	return err
}
report, err := stack.Sync(prstack.SyncOptions{
	Log: func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
})
```

See [`examples/library/main.go`](examples/library/main.go) for a complete runnable example covering `Load`, `Sync`, `Clean`, `Link`, `ListPRsIn`, and `ParseManifest`.

## License

MIT — see [LICENSE](LICENSE).
