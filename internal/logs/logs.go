// Package logs resolves and streams the installed cake-bot service log.
package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/travisennis/cake-bot/internal/setup"
)

const unitName = "cake-bot.service"

// Options describe which part of the service log to read.
type Options struct {
	Paths  setup.Paths
	Stdout io.Writer
	Stderr io.Writer
	Lines  int
	Follow bool
}

// Runner streams the output of one platform command. Tests replace it so log
// resolution never touches a real launchd or systemd daemon.
type Runner interface {
	Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error
}

// ErrInterrupted reports a command that stopped because the user interrupted
// it.
var ErrInterrupted = errors.New("interrupted")

// Run streams the installed service log selected by opts.Paths.Goos.
func Run(ctx context.Context, opts Options, runner Runner) error {
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	if opts.Lines < 0 {
		return errors.New("-n must be zero or greater")
	}
	call, err := resolve(opts.Paths, opts.Lines, opts.Follow)
	if err != nil {
		return err
	}
	if err := runner.Run(ctx, opts.Stdout, opts.Stderr, call.name, call.args...); err != nil {
		if errors.Is(err, ErrInterrupted) || ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("read service log: %w", err)
	}
	return nil
}

type invocation struct {
	name string
	args []string
}

func resolve(paths setup.Paths, lines int, follow bool) (invocation, error) {
	switch paths.Goos {
	case "darwin":
		if !regularFile(paths.LaunchAgentPath()) {
			return invocation{}, fmt.Errorf("launchd service is not installed (%s); run \"cake-bot service install\"", paths.LaunchAgentPath())
		}
		if !regularFile(paths.LogPath) {
			return invocation{}, fmt.Errorf("service log does not exist yet: %s; run \"cake-bot service status\" after the service starts", paths.LogPath)
		}
		return tail(paths.LogPath, lines, follow), nil
	case "linux":
		if !regularFile(paths.SystemdUnitPath()) {
			return invocation{}, fmt.Errorf("systemd user unit is not installed (%s); run \"cake-bot service install\"", paths.SystemdUnitPath())
		}
		if regularFile(paths.LogPath) {
			return tail(paths.LogPath, lines, follow), nil
		}
		args := []string{"--user", "-u", unitName, "-n", strconv.Itoa(lines), "--no-pager"}
		if follow {
			args = append(args, "--follow")
		}
		return invocation{name: "journalctl", args: args}, nil
	default:
		return invocation{}, fmt.Errorf("service logs are not supported on %s", paths.Goos)
	}
}

func tail(path string, lines int, follow bool) invocation {
	args := []string{"-n", strconv.Itoa(lines)}
	if follow {
		args = append(args, "-f")
	}
	return invocation{name: "tail", args: append(args, path)}
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// ExecRunner runs a platform command with its output streamed to the given
// writers.
type ExecRunner struct{}

// Run starts name and waits for it. Interrupting the context stops the child
// and reports ErrInterrupted so callers can exit cleanly on Ctrl-C.
func (ExecRunner) Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if ctx.Err() != nil || interrupted(err) {
			return ErrInterrupted
		}
		return err
	case <-ctx.Done():
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		return ErrInterrupted
	}
}

func interrupted(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return false
	}
	return status.Signal() == syscall.SIGINT || status.Signal() == syscall.SIGTERM
}
