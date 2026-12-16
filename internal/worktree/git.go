package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	queryTimeout  = 10 * time.Second
	removeTimeout = 30 * time.Second
	gitOutputCap  = 8 << 20
)

var errGitOutput = errors.New("git output exceeded 8 MiB")

type gitOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (o *gitOutput) Write(p []byte) (int, error) {
	if len(p) > gitOutputCap-o.buf.Len() {
		o.overflow = true
		return 0, errGitOutput
	}
	return o.buf.Write(p)
}

func gitEnv() []string {
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") && !strings.HasPrefix(v, "LC_ALL=") {
			env = append(env, v)
		}
	}
	return append(env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=")
}

// index is used only to inspect a missing worktree's verified private index.
func runGit(ctx context.Context, timeout time.Duration, index string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	flags := []string{"--no-optional-locks", "-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false", "-c", "submodule.recurse=false",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(ctx, "git", append(flags, args...)...)
	cmd.Env = gitEnv()
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	// A filter or other Git child must not outlive a timed-out inspection.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	var stdout, stderr gitOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case stdout.overflow || stderr.overflow:
		return "", errGitOutput
	case err != nil:
		message := strings.TrimSpace(stderr.buf.String())
		if len(message) > 1024 {
			message = message[:1024]
		}
		if message != "" {
			return "", fmt.Errorf("git: %w: %s", err, message)
		}
		return "", fmt.Errorf("git: %w", err)
	}
	return stdout.buf.String(), nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	return runGit(ctx, queryTimeout, "", append([]string{"--git-dir", dir}, args...)...)
}

func gitExit(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}

func oid(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func unborn(head string) bool {
	return strings.Trim(head, "0") == ""
}
