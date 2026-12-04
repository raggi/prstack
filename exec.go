package prstack

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ── subprocess helpers ────────────────────────────────────────────────────────

type commandRunner struct {
	dir string
}

func newCommandRunner(dir string) (commandRunner, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return commandRunner{}, fmt.Errorf("repository directory: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return commandRunner{}, fmt.Errorf("repository directory: %w", err)
	}
	if !info.IsDir() {
		return commandRunner{}, fmt.Errorf("repository directory %q is not a directory", abs)
	}
	return commandRunner{dir: abs}, nil
}

// runResult holds the output of a subprocess call.
type runResult struct {
	Stdout string
	Stderr string
	Code   int
}

func (runner commandRunner) runCmd(stdin string, args ...string) runResult {
	return runner.runCmdWithEnv(stdin, nil, args...)
}

func (runner commandRunner) runCmdWithEnv(stdin string, extraEnv []string, args ...string) runResult {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = runner.dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = 1
			stderr.WriteString(err.Error())
		}
	}
	return runResult{
		Stdout: strings.TrimRight(stdout.String(), "\n"),
		Stderr: strings.TrimRight(stderr.String(), "\n"),
		Code:   code,
	}
}

// git runs a git command without failing hard; check .Code.
func (runner commandRunner) git(args ...string) runResult {
	return runner.runCmd("", append([]string{"git"}, args...)...)
}

// gitOutErr runs a git command and returns its error.
func (runner commandRunner) gitOutErr(args ...string) (string, error) {
	r := runner.git(args...)
	if r.Code != 0 {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), r.Stderr)
	}
	return r.Stdout, nil
}

// ghOutErr runs a gh command and returns its error.
func (runner commandRunner) ghOutErr(args ...string) (string, error) {
	r := runner.runCmd("", append([]string{"gh"}, args...)...)
	if r.Code != 0 {
		return "", fmt.Errorf("gh %s: %s", strings.Join(args, " "), r.Stderr)
	}
	return r.Stdout, nil
}

// passthrough runs a command inheriting the terminal (interactive use).
func (runner commandRunner) passthrough(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = runner.dir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
