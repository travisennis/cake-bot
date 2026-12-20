// Package doctor validates an installed cake-bot without contacting Telegram
// or starting a model unless the caller explicitly opts into a network check.
package doctor

import (
	"bytes"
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
	RunHooks    bool
	GetMe       func(context.Context, string) (telegram.BotInfo, error)
	RunHook     func(context.Context, string, []string, []byte, string, ...string) ([]byte, error)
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
	if opts.RunHook == nil {
		opts.RunHook = runHook
	}

	report := Report{Config: opts.Paths.ConfigPath}
	cfg, warnings, cfgErr := config.LoadWithWarnings(opts.Paths.ConfigPath)
	if cfgErr != nil {
		report.add("config", StatusError, "%s: %v", opts.Paths.ConfigPath, cfgErr)
	} else {
		detail := fmt.Sprintf("%s (%d projects, default %s)", opts.Paths.ConfigPath, len(cfg.Projects), cfg.DefaultProject)
		if len(warnings) > 0 {
			report.add("config", StatusWarning, "%s; %s", detail, strings.Join(warnings, "; "))
		} else {
			report.add("config", StatusOK, "%s", detail)
		}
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
	if cfgErr == nil {
		addStateProjectChecks(&report, cfg)
	}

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

func addStateProjectChecks(report *Report, cfg config.Config) {
	data, exists, err := state.Peek(cfg.StatePath)
	if err != nil || !exists {
		return
	}
	if data.OwnerID != 0 && data.OwnerID != cfg.OwnerID {
		report.add("state owner", StatusError, "saved owner %d differs from configured owner %d; startup will refuse; use a separate state_path or restore owner_id", data.OwnerID, cfg.OwnerID)
	}
	ordered := data.ProjectNames()
	sort.Strings(ordered)
	for _, name := range ordered {
		root, configured := cfg.Projects[name]
		if configured {
			if old, ok := data.ProjectPaths[name]; ok && old != root {
				report.add("state project:"+name, StatusError, "saved path %s differs from configured %s; startup will refuse", old, root)
			}
			continue
		}
		if work := data.ProjectWork(name); work != "" {
			report.add("state project:"+name, StatusError, "saved project is no longer configured but still has %s; restore it and use /stop %s before removing it", work, name)
		} else {
			report.add("state project:"+name, StatusWarning, "saved project is no longer configured; startup will retire it")
		}
	}
	if data.DefaultLane != "" {
		if _, ok := cfg.Projects[data.DefaultLane]; !ok {
			report.add("state default", StatusWarning, "saved default project %q is no longer configured; startup will use %q", data.DefaultLane, cfg.DefaultProject)
		}
	}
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
			detail := "registered in " + hook.registeredPath
			if !hook.failClosed {
				detail += " (fail_closed is not set)"
			}
			report.add("hook:"+name, StatusOK, "%s", detail)
		case hook.installed:
			detail := fmt.Sprintf("hook files exist but are not registered in %s", filepath.Join(root, ".cake", "hooks.json"))
			if hook.problem != "" {
				detail += "; " + hook.problem
			}
			report.add("hook:"+name, StatusWarning, "%s", detail)
		}
		if opts.RunHooks && hook.installed && hookErr == nil {
			if err := runProjectHook(root, opts); err != nil {
				report.add("hook run:"+name, StatusError, "%s: %v", root, err)
			} else {
				report.add("hook run:"+name, StatusOK, "sample UserPromptSubmit emitted context")
			}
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
		case "invalid":
			detail := "project trust record is invalid"
			if reason := strings.TrimSpace(status.Data.InvalidReason); reason != "" {
				detail += ": " + reason
			}
			report.add("trust:"+name, StatusError, "%s; run cake trust in %s", detail, root)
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
			report.add("python3", StatusOK, "%s (from the invoking PATH; the service may use a different PATH)", path)
		}
	}
}

func runProjectHook(root string, opts Options) error {
	pythonPath, err := opts.LookPath("python3")
	if err != nil {
		return fmt.Errorf("python3: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stdin := []byte("{\"hook_event_name\":\"UserPromptSubmit\",\"session_id\":\"doctor\"}\n")
	out, err := opts.RunHook(ctx, root, hookEnvironment("telegram"), stdin, pythonPath, ".cake/hooks/interaction_context.py")
	if err != nil {
		return err
	}
	var payload struct {
		AdditionalContext string `json:"additional_context"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return fmt.Errorf("hook output is not JSON: %w", err)
	}
	if strings.TrimSpace(payload.AdditionalContext) == "" {
		return errors.New("hook output has no additional_context")
	}
	return nil
}

func hookEnvironment(channel string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "CAKE_INTERACTION_CHANNEL=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "CAKE_INTERACTION_CHANNEL="+channel)
}

func runHook(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return stdout.Bytes(), fmt.Errorf("%s: %w", name, err)
		}
		return stdout.Bytes(), fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	return stdout.Bytes(), nil
}

type doctorTrustReport struct {
	Data struct {
		State         string              `json:"state"`
		InvalidReason string              `json:"invalid_reason"`
		Changes       []doctorTrustChange `json:"changes"`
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
	installed      bool
	registered     bool
	failClosed     bool
	registeredPath string
	problem        string
}

func inspectProjectHook(root string) (projectHookStatus, error) {
	status := projectHookStatus{}
	script := filepath.Join(root, ".cake", "hooks", "interaction_context.py")
	markdown := filepath.Join(root, ".cake", "hooks", "telegram.md")
	scriptExists, err := regularFile(script)
	if err != nil {
		return status, err
	}
	markdownExists, err := regularFile(markdown)
	if err != nil {
		return status, err
	}
	scriptContent := false
	if scriptExists {
		scriptContent, err = fileHasContent(script)
		if err != nil {
			return status, err
		}
	}
	markdownContent := false
	if markdownExists {
		markdownContent, err = fileHasContent(markdown)
		if err != nil {
			return status, err
		}
	}
	for _, path := range []string{filepath.Join(root, ".cake", "hooks.json"), filepath.Join(root, ".cake", "hooks.local.json")} {
		matched, failClosed, exists, err := setup.InspectHookFile(path)
		if err != nil {
			status.installed = scriptExists || markdownExists || exists
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			return status, fmt.Errorf("%s: %w", rel, err)
		}
		if matched {
			status.registered = true
			status.registeredPath = path
			status.failClosed = status.failClosed || failClosed
		}
	}
	status.installed = scriptExists || markdownExists || status.registered
	if !status.installed {
		return status, nil
	}
	if status.registered {
		switch {
		case !scriptExists:
			return status, errors.New("hook is registered but .cake/hooks/interaction_context.py is missing")
		case !markdownExists:
			return status, errors.New("hook is registered but .cake/hooks/telegram.md is missing")
		case !scriptContent:
			return status, errors.New(".cake/hooks/interaction_context.py is empty")
		case !markdownContent:
			return status, errors.New(".cake/hooks/telegram.md is empty")
		}
		return status, nil
	}
	problems := make([]string, 0, 4)
	if !scriptExists {
		problems = append(problems, ".cake/hooks/interaction_context.py is missing")
	} else if !scriptContent {
		problems = append(problems, ".cake/hooks/interaction_context.py is empty")
	}
	if !markdownExists {
		problems = append(problems, ".cake/hooks/telegram.md is missing")
	} else if !markdownContent {
		problems = append(problems, ".cake/hooks/telegram.md is empty")
	}
	status.problem = strings.Join(problems, "; ")
	return status, nil
}

func fileHasContent(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, 4096)
	for {
		n, readErr := f.Read(buf)
		if n > 0 && len(bytes.TrimSpace(buf[:n])) > 0 {
			return true, nil
		}
		if errors.Is(readErr, io.EOF) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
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
