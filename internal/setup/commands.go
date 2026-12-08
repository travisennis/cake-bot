package setup

import (
	"fmt"
	"os/exec"
	"strings"
)

// Commands runs a host command and returns its combined output. Tests replace
// it so setup never touches a real launchd or systemd daemon.
type Commands interface {
	Run(name string, args ...string) ([]byte, error)
}

// DirCommands runs a host command in a selected working directory. Project
// commands use it for cake trust, which is rooted at a project directory.
type DirCommands interface {
	RunDir(dir, name string, args ...string) ([]byte, error)
}

// ExecCommands runs commands on the host.
type ExecCommands struct{}

// ExecDirCommands runs commands on the host in dir.
type ExecDirCommands struct{}

// Run executes name and returns stdout and stderr together.
func (ExecCommands) Run(name string, args ...string) ([]byte, error) {
	return runCommand("", name, args...)
}

// RunDir executes name in dir and returns stdout and stderr together.
func (ExecDirCommands) RunDir(dir, name string, args ...string) ([]byte, error) {
	return runCommand(dir, name, args...)
}

func runCommand(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return out, nil
	}
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, fmt.Errorf("%s: %w: %s", name, err, detail)
}
