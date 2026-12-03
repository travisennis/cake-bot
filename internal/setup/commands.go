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

// ExecCommands runs commands on the host.
type ExecCommands struct{}

// Run executes name and returns stdout and stderr together.
func (ExecCommands) Run(name string, args ...string) ([]byte, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err == nil {
		return out, nil
	}
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, fmt.Errorf("%s: %w: %s", name, err, detail)
}
