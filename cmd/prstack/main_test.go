package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIHelpAndInvalidFlags(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "prstack")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	// Run from a non-git directory: --help and `sync --help` must exit 0
	// without trying to load a git repo or execute sync.
	nonGitDir := t.TempDir()

	for _, args := range [][]string{{"--help"}, {"sync", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := exec.Command(bin, args...)
			cmd.Dir = nonGitDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("prstack %v exited with %v:\n%s", args, err, out)
			}
			s := string(out)
			if !strings.Contains(s, "prstack.base") || !strings.Contains(s, "git config") {
				t.Fatalf("help output missing prstack.base git config documentation:\n%s", s)
			}
		})
	}

	t.Run("unknown flag after command", func(t *testing.T) {
		cmd := exec.Command(bin, "sync", "--no-such-flag")
		cmd.Dir = nonGitDir
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit for unknown flag, got success:\n%s", out)
		}
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
			t.Fatalf("expected exit code 2, got %v:\n%s", err, out)
		}
		if strings.Contains(string(out), "not a git repository") {
			t.Fatalf("unknown flag should fail before loading git repo:\n%s", out)
		}
	})
}
