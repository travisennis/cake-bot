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
	"path/filepath"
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
	Paths       setup.Paths
	TokenFile   string
	Getenv      func(string) string
	LookPath    func(string) (string, error)
	Commands    setup.Commands
	DirCommands setup.DirCommands
	UID         int
	Network     bool
	GetMe       func(context.Context, string) (telegram.BotInfo, error)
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
	if opts.DirCommands == nil {
		opts.DirCommands = setup.ExecDirCommands{}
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
		addProjectHealthChecks(&report, cfg, opts)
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

func addProjectHealthChecks(report *Report, cfg config.Config, opts Options) {
	names := make([]string, 0, len(cfg.Projects))
	for name := range cfg.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	cakePath, cakeErr := opts.LookPath(cfg.CakeBinary)
	hooksSeen := false
	for _, name := range names {
		root := cfg.Projects[name]
		hook, hookErr := inspectProjectHook(root)
		hooksSeen = hooksSeen || hook.installed
		switch {
		case hookErr != nil:
			report.add("hook:"+name, StatusError, "%s: %v", root, hookErr)
		case hook.registered:
			report.add("hook:"+name, StatusOK, "registered in %s", filepath.Join(root, ".cake", "hooks.json"))
		case hook.installed:
			report.add("hook:"+name, StatusWarning, "hook files exist but are not registered in %s", filepath.Join(root, ".cake", "hooks.json"))
		}

		cakeDir := filepath.Join(root, ".cake")
		info, err := os.Stat(cakeDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			report.add("trust:"+name, StatusError, "%s: %v", cakeDir, err)
			continue
		}
		if !info.IsDir() {
			report.add("trust:"+name, StatusError, "%s is not a directory", cakeDir)
			continue
		}
		if cakeErr != nil {
			report.add("trust:"+name, StatusWarning, "skipped; cake executable unavailable: %v", cakeErr)
			continue
		}
		out, err := opts.DirCommands.RunDir(root, cakePath, "trust", "--status", "--json")
		if err != nil {
			report.add("trust:"+name, StatusError, "cake trust --status failed in %s: %v", root, err)
			continue
		}
		var status doctorTrustReport
		if err := json.Unmarshal(out, &status); err != nil {
			report.add("trust:"+name, StatusError, "parse cake trust status in %s: %v", root, err)
			continue
		}
		switch status.Data.State {
		case "trusted":
			report.add("trust:"+name, StatusOK, "trusted")
		case "not_required":
			if hook.installed {
				report.add("trust:"+name, StatusWarning, "hook is installed but cake reports no trust requirement")
			} else {
				report.add("trust:"+name, StatusOK, "no authority-bearing .cake files")
			}
		case "untrusted":
			report.add("trust:"+name, StatusError, "project is untrusted; run cake trust in %s", root)
		case "changed":
			report.add("trust:"+name, StatusError, "project changed%s; run cake trust in %s", trustChangeDetail(status.Data.Changes), root)
		default:
			report.add("trust:"+name, StatusError, "cake trust returned unknown state %q in %s", status.Data.State, root)
		}
	}
	if hooksSeen {
		if path, err := opts.LookPath("python3"); err != nil {
			report.add("python3", StatusError, "%q not found: %v; the interaction hook needs it on the service PATH", "python3", err)
		} else {
			report.add("python3", StatusOK, "%s", path)
		}
	}
}

type doctorTrustReport struct {
	Data struct {
		State   string              `json:"state"`
		Changes []doctorTrustChange `json:"changes"`
	} `json:"data"`
}

type doctorTrustChange struct {
	Change string `json:"change"`
	Path   string `json:"path"`
}

func trustChangeDetail(changes []doctorTrustChange) string {
	if len(changes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(changes))
	for _, change := range changes {
		if change.Path == "" {
			continue
		}
		if change.Change == "" {
			parts = append(parts, change.Path)
		} else {
			parts = append(parts, change.Change+": "+change.Path)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

type projectHookStatus struct {
	installed  bool
	registered bool
}

func inspectProjectHook(root string) (projectHookStatus, error) {
	status := projectHookStatus{}
	script := filepath.Join(root, ".cake", "hooks", "interaction_context.py")
	markdown := filepath.Join(root, ".cake", "hooks", "telegram.md")
	hooksPath := filepath.Join(root, ".cake", "hooks.json")
	scriptExists, err := regularFile(script)
	if err != nil {
		return status, err
	}
	markdownExists, err := regularFile(markdown)
	if err != nil {
		return status, err
	}
	registered, hooksExists, err := hookRegistration(hooksPath)
	if err != nil {
		status.installed = scriptExists || hooksExists
		return status, err
	}
	status.installed = scriptExists || registered
	status.registered = registered
	if !status.installed {
		return status, nil
	}
	if !scriptExists {
		return status, errors.New("hook is registered but .cake/hooks/interaction_context.py is missing")
	}
	if !markdownExists {
		return status, errors.New("hook is installed but .cake/hooks/telegram.md is missing")
	}
	return status, nil
}

func hookRegistration(path string) (registered, exists bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !info.Mode().IsRegular() {
		return false, true, fmt.Errorf("%s is not a regular file", path)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return false, true, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(contents, &top); err != nil {
		return false, true, fmt.Errorf("parse hooks.json: %w", err)
	}
	if top == nil {
		return false, true, errors.New("hooks.json must contain a JSON object")
	}
	var hooks map[string]json.RawMessage
	if raw, ok := top["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return false, true, fmt.Errorf("hooks.json hooks must be an object: %w", err)
		}
	}
	raw, ok := hooks["UserPromptSubmit"]
	if !ok {
		return false, true, nil
	}
	var groups []json.RawMessage
	if err := json.Unmarshal(raw, &groups); err != nil {
		return false, true, fmt.Errorf("hooks.json UserPromptSubmit must be an array: %w", err)
	}
	for _, group := range groups {
		var parsed struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(group, &parsed); err != nil {
			return false, true, fmt.Errorf("parse UserPromptSubmit group: %w", err)
		}
		for _, hook := range parsed.Hooks {
			if strings.Contains(hook.Command, "interaction_context.py") {
				return true, true, nil
			}
		}
	}
	return false, true, nil
}

func regularFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", path)
	}
	return true, nil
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
