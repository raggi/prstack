package prstack

import (
	"os"
	"path/filepath"
	"strings"
)

// amendHistory reads old-to-new commit identities from this worktree's HEAD
// reflog. Missing or expired records leave matching to the other rules.
func (runner commandRunner) amendHistory() map[string][]string {
	history := make(map[string][]string)
	path, err := runner.gitOutErr("rev-parse", "--git-path", "logs/HEAD")
	if err != nil {
		return history
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(runner.dir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return history
	}
	for _, line := range strings.Split(string(data), "\n") {
		meta, message, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasPrefix(message, "commit (amend): ") {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 2 || fields[0] == fields[1] {
			continue
		}
		// Read both SHAs from the record itself. Adjacent reflog entries
		// may no longer be adjacent operations after reflog expiration.
		history[fields[1]] = append(history[fields[1]], fields[0])
	}
	return history
}

func priorCommits(sha string, history map[string][]string) []string {
	seen := map[string]bool{sha: true}
	pending := append([]string(nil), history[sha]...)
	var prior []string
	for len(pending) > 0 {
		old := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[old] {
			continue
		}
		seen[old] = true
		prior = append(prior, old)
		pending = append(pending, history[old]...)
	}
	return prior
}
