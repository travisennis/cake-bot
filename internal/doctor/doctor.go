// Package doctor validates an installed cake-bot without contacting Telegram
// or starting a model unless the caller explicitly opts into a network check.
package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/envfile"
	"github.com/travisennis/cake-bot/internal/setup"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

type Status string

const (
	StatusOK      Status = "ok"
	StatusWarning Status = "warning"
	StatusError   Status = "error"
)

// Check is one acceptance result.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
}

// Summary counts checks by status.
type Summary struct {
	OK       int `json:"ok"`
	Warnings int `json:"warnings"`
	Errors   int `json:"errors"`
}

// Report is the complete doctor result. Detail never contains a token value or
// a full environment file.
type Report struct {
	Config  string  `json:"config"`
	Checks  []Check `json:"checks"`
	Summary Summary `json:"summary"`
}

// Failed reports whether a required check failed.
func (r Report) Failed() bool {
	return r.Summary.Errors > 0
}

// Options supplies the installed paths and host seams. TokenFile is an explicit
// override; when empty the environment token or the path beside the
// configuration is used, matching the bridge.
type Options struct {
	Paths     setup.Paths
	TokenFile string
	Getenv    func(string) string
	LookPath  func(string) (string, error)
	Commands  setup.Commands
	UID       int
	Network   bool
	GetMe     func(context.Context, string) (telegram.BotInfo, error)
}

// Run evaluates the installation. It never writes configuration, token, env,
// or state files, and it does not read the state lock.
func Run(opts Options) Report {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Commands == nil {
		opts.Commands = setup.ExecCommands{}
	}
	if opts.Paths.Goos == "" {
		opts.Paths.Goos = runtime.GOOS
	}
	if opts.GetMe == nil {
		opts.GetMe = func(ctx context.Context, token string) (telegram.BotInfo, error) {
			return telegram.New(token).GetMe(ctx)
		}
	}

	report := Report{Config: opts.Paths.ConfigPath}
	cfg, cfgErr := config.Load(opts.Paths.ConfigPath)
	if cfgErr != nil {
		report.add("config", StatusError, "%s: %v", opts.Paths.ConfigPath, cfgErr)
	} else {
		report.add("config", StatusOK, "%s (%d projects, default %s)", opts.Paths.ConfigPath, len(cfg.Projects), cfg.DefaultProject)
		addProjectChecks(&report, cfg)
		addBinaryChecks(&report, cfg, opts.LookPath)
	}

	token, tokenOK := addTokenCheck(&report, opts)
	addEnvCheck(&report, opts.Paths)

	statePath := opts.Paths.StatePath
	if cfgErr == nil {
		statePath = cfg.StatePath
	}
	addStateCheck(&report, statePath)

	addServiceCheck(&report, opts)

	if opts.Network {
		if !tokenOK {
			report.add("telegram", StatusWarning, "skipped; no usable token")
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			info, err := opts.GetMe(ctx, token)
			if err != nil {
				report.add("telegram", StatusError, "getMe failed: %v", err)
			} else {
				report.add("telegram", StatusOK, "@%s (topics enabled: %t)", info.Username, info.HasTopicsEnabled)
			}
		}
	}
	return report
}

func (r *Report) add(name string, status Status, format string, args ...any) {
	r.Checks = append(r.Checks, Check{Name: name, Status: status, Detail: fmt.Sprintf(format, args...)})
	switch status {
	case StatusOK:
		r.Summary.OK++
	case StatusWarning:
		r.Summary.Warnings++
	case StatusError:
		r.Summary.Errors++
	}
}

func addProjectChecks(report *Report, cfg config.Config) {
	names := make([]string, 0, len(cfg.Projects))
	for name := range cfg.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		report.add("project:"+name, StatusOK, "%s", cfg.Projects[name])
	}
	report.add("default project", StatusOK, "%s", cfg.DefaultProject)
}

func addBinaryChecks(report *Report, cfg config.Config, lookPath func(string) (string, error)) {
	if path, err := lookPath(cfg.CakeBinary); err != nil {
		report.add("cake", StatusError, "%q not found: %v; run cake-bot setup -cake /path/to/cake", cfg.CakeBinary, err)
	} else {
		report.add("cake", StatusOK, "%s", path)
	}
	if !cfg.Compaction.Enabled {
		report.add("compactor", StatusOK, "disabled")
		return
	}
	path, err := lookPath(cfg.Compaction.Binary)
	if err != nil {
		report.add("compactor", StatusError, "%q not found: %v; install cake-compact or disable compaction", cfg.Compaction.Binary, err)
		return
	}
	report.add("compactor", StatusOK, "%s", path)
}

func addTokenCheck(report *Report, opts Options) (string, bool) {
	if opts.TokenFile != "" {
		return inspectTokenFile(report, opts.TokenFile, "token")
	}
	if token := strings.TrimSpace(opts.Getenv("TELEGRAM_BOT_TOKEN")); token != "" {
		report.add("token", StatusOK, "TELEGRAM_BOT_TOKEN is set (value not shown)")
		return token, true
	}
	return inspectTokenFile(report, opts.Paths.TokenPath, "token")
}

func inspectTokenFile(report *Report, path, name string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.add(name, StatusError, "%s is missing; run cake-bot setup or set TELEGRAM_BOT_TOKEN", path)
		} else {
			report.add(name, StatusError, "%s: %v", path, err)
		}
		return "", false
	}
	detail := fmt.Sprintf("%s (mode %04o, %d bytes)", path, info.Mode().Perm(), info.Size())
	if !info.Mode().IsRegular() {
		report.add(name, StatusError, "%s is not a regular file", path)
		return "", false
	}
	if info.Mode().Perm()&0077 != 0 {
		report.add(name, StatusError, "%s has mode %04o; the token file must be 0600 or stricter", path, info.Mode().Perm())
		return "", false
	}
	if info.Size() == 0 || info.Size() > 4096 {
		report.add(name, StatusError, "%s is empty or larger than 4096 bytes", path)
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		report.add(name, StatusError, "%s: %v", path, err)
		return "", false
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 4097))
	closeErr := f.Close()
	if readErr == nil {
		readErr = closeErr
	}
	if readErr != nil {
		report.add(name, StatusError, "%s: %v", path, readErr)
		return "", false
	}
	if len(data) > 4096 {
		report.add(name, StatusError, "%s is larger than 4096 bytes", path)
		return "", false
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		report.add(name, StatusError, "%s is empty", path)
		return "", false
	}
	report.add(name, StatusOK, "%s", detail)
	return token, true
}

func addEnvCheck(report *Report, paths setup.Paths) {
	path := paths.EnvPath()
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.add("env", StatusError, "%s is missing; run cake-bot setup to create it", path)
		} else {
			report.add("env", StatusError, "%s: %v", path, err)
		}
		return
	}
	if !info.Mode().IsRegular() {
		report.add("env", StatusError, "%s is not a regular file", path)
		return
	}
	entries, exists, err := envfile.Load(path)
	if err != nil {
		report.add("env", StatusError, "%s", err)
		return
	}
	if !exists {
		report.add("env", StatusError, "%s is missing; run cake-bot setup to create it", path)
		return
	}
	report.add("env", StatusOK, "%s (mode %04o, %d bytes, %d variables)", path, info.Mode().Perm(), info.Size(), len(entries))
}

func addStateCheck(report *Report, path string) {
	inspection, err := state.Inspect(path)
	if err != nil {
		report.add("state", StatusError, "%s: %v", path, err)
		return
	}
	if !inspection.Exists {
		report.add("state", StatusError, "%s is missing; start cake-bot once to create it", path)
		return
	}
	if inspection.Mode&0077 != 0 {
		report.add("state", StatusError, "%s has mode %04o; state must be 0600 or stricter", path, inspection.Mode)
		return
	}
	if inspection.SchemaVersion != state.CurrentSchemaVersion {
		report.add("state", StatusWarning, "%s is schema %d; it will be backed up and migrated on next start", path, inspection.SchemaVersion)
		return
	}
	report.add("state", StatusOK, "%s (schema %d, %d bytes, mode %04o)", path, inspection.SchemaVersion, inspection.Size, inspection.Mode)
}

func addServiceCheck(report *Report, opts Options) {
	service := setup.Service{
		Paths:    opts.Paths,
		Commands: opts.Commands,
		Out:      io.Discard,
		PATH:     opts.Getenv("PATH"),
		UID:      opts.UID,
	}
	switch opts.Paths.Goos {
	case "darwin":
		if _, err := service.Status(); err != nil {
			report.add("service", StatusWarning, "launchd %s is not loaded; run cake-bot service status", opts.Paths.Label)
			return
		}
		report.add("service", StatusOK, "launchd %s is loaded", opts.Paths.Label)
	case "linux":
		if _, err := service.Status(); err != nil {
			report.add("service", StatusWarning, "systemd cake-bot.service is not active; run cake-bot service status")
			return
		}
		report.add("service", StatusOK, "systemd cake-bot.service is active")
	default:
		report.add("service", StatusWarning, "unsupported on %s; run cake-bot in the foreground", opts.Paths.Goos)
	}
}

// WriteText writes the human-readable acceptance report.
func WriteText(w io.Writer, report Report) error {
	if _, err := fmt.Fprintf(w, "doctor: %s\n", report.Config); err != nil {
		return err
	}
	for _, check := range report.Checks {
		if _, err := fmt.Fprintf(w, "[%s] %s: %s\n", check.Status, check.Name, check.Detail); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "summary: %d ok, %d warning(s), %d error(s)\n", report.Summary.OK, report.Summary.Warnings, report.Summary.Errors)
	return err
}

// WriteJSON writes a stable machine-readable acceptance report.
func WriteJSON(w io.Writer, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}
