package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/state"
)

var projectAliasPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// ProjectInfo is one configured project for `cake-bot project list`.
type ProjectInfo struct {
	Alias   string `json:"alias"`
	Path    string `json:"path"`
	Default bool   `json:"default"`
}

// AddOptions describes one project registration.
type AddOptions struct {
	Directory string
	Alias     string
	Default   bool
	Hook      bool
	Trust     bool
	DryRun    bool
}

// RemoveOptions describes one project retirement.
type RemoveOptions struct {
	Alias   string
	Default string
	DryRun  bool
}

// ProjectManager owns project registration, retirement, and listing. Commands
// control the background service; DirCommands run cake trust in a project root.
type ProjectManager struct {
	Paths       Paths
	Out         io.Writer
	Err         io.Writer
	Getwd       func() (string, error)
	LookPath    func(string) (string, error)
	Commands    Commands
	DirCommands DirCommands
	UID         int
	PathEnv     string
}

func (m ProjectManager) out() io.Writer {
	if m.Out == nil {
		return io.Discard
	}
	return m.Out
}

func (m ProjectManager) errOut() io.Writer {
	if m.Err == nil {
		return io.Discard
	}
	return m.Err
}

func (m ProjectManager) getwd() func() (string, error) {
	if m.Getwd != nil {
		return m.Getwd
	}
	return os.Getwd
}

func (m ProjectManager) lookPath() func(string) (string, error) {
	if m.LookPath != nil {
		return m.LookPath
	}
	return exec.LookPath
}

func (m ProjectManager) commands() Commands {
	if m.Commands != nil {
		return m.Commands
	}
	return ExecCommands{}
}

func (m ProjectManager) dirCommands() DirCommands {
	if m.DirCommands != nil {
		return m.DirCommands
	}
	return ExecDirCommands{}
}

func (m ProjectManager) service() Service {
	uid := m.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	return Service{
		Paths:    m.Paths,
		Commands: m.commands(),
		Out:      m.out(),
		PATH:     m.PathEnv,
		UID:      uid,
	}
}

// Add registers one project, optionally scaffolding the Telegram interaction
// hook. Validation and the trust preflight happen before any write. The
// configuration is written before the hook so a configuration failure cannot
// leave a trusted hook for an unregistered project; hook and configuration
// writes are rolled back together if trust or hook installation fails.
func (m ProjectManager) Add(opts AddOptions) error {
	cfg, warnings, err := config.LoadWithWarnings(m.Paths.ConfigPath)
	if err != nil {
		return fmt.Errorf("configuration: %w; run cake-bot setup first", err)
	}
	config.WriteWarnings(m.errOut(), warnings)
	directory := strings.TrimSpace(opts.Directory)
	if directory == "" {
		directory, err = m.getwd()()
		if err != nil {
			return err
		}
	}
	projectRoot, err := canonicalProjectDir(directory)
	if err != nil {
		return err
	}
	alias := strings.TrimSpace(opts.Alias)
	if alias == "" {
		alias = sanitizeAlias(filepath.Base(projectRoot))
	}
	originalDefault := cfg.DefaultProject
	existed := false
	if existing, ok := cfg.Projects[alias]; ok {
		existed = true
		if existing != projectRoot {
			return fmt.Errorf("project alias %q already points to %s, not %s", alias, existing, projectRoot)
		}
	} else {
		if err := validateProjectAlias(alias); err != nil {
			return err
		}
		for name, path := range cfg.Projects {
			if strings.EqualFold(name, alias) {
				return fmt.Errorf("project alias %q conflicts with configured alias %q (aliases ignore case)", alias, name)
			}
			if path == projectRoot {
				return fmt.Errorf("project directory %s is already configured as %q", projectRoot, name)
			}
		}
		cfg.Projects[alias] = projectRoot
	}
	if opts.Default {
		cfg.DefaultProject = alias
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	added := !existed
	defaultChanged := opts.Default && originalDefault != alias
	configChanged := added || defaultChanged
	if opts.Trust && !opts.Hook {
		return errors.New("-trust requires -hook")
	}

	var cakePath string
	if opts.Hook {
		cakePath, err = m.resolveCake(cfg.CakeBinary)
		if err != nil {
			return err
		}
		if _, err := m.lookPath()("python3"); err != nil {
			return fmt.Errorf("python3 not found: %w; the interaction hook needs it on PATH", err)
		}
		report, err := m.checkProjectTrust(projectRoot, cakePath)
		if err != nil {
			return err
		}
		safe := report.Data.State == "trusted" || report.Data.State == "not_required"
		if !safe && !opts.Trust && !opts.DryRun {
			return fmt.Errorf("project %s is %s (%s); review it and run cake trust in %s, or pass -trust to write and trust the new snapshot", alias, report.Data.State, trustDetail(report), projectRoot)
		}
		if opts.DryRun && !safe {
			fmt.Fprintf(m.out(), "Project trust state is %s (%s); a real run without -trust would stop here.\n", report.Data.State, trustDetail(report))
		}
	}

	configWritten := false
	if configChanged && !opts.DryRun {
		if err := backupConfig(m.Paths.ConfigPath); err != nil {
			return err
		}
		if err := writeConfig(m.Paths.ConfigPath, cfg); err != nil {
			return err
		}
		configWritten = true
	}

	var snapshot *hookFilesSnapshot
	if opts.Hook {
		if !opts.DryRun {
			snapshot, err = snapshotHookFiles(projectRoot)
			if err != nil {
				return m.rollbackAdd(configWritten, nil, err)
			}
		}
		if err := m.installInteractionHook(projectRoot, opts.DryRun); err != nil {
			return m.rollbackAdd(configWritten, snapshot, err)
		}
		if !opts.DryRun {
			if err := m.trustProject(projectRoot, cakePath); err != nil {
				return m.rollbackAdd(configWritten, snapshot, err)
			}
		}
	}

	switch {
	case opts.DryRun && added:
		fmt.Fprintf(m.out(), "Would add project %q: %s\n", alias, projectRoot)
		if defaultChanged {
			fmt.Fprintf(m.out(), "Would set default project to %q\n", alias)
		}
	case opts.DryRun && defaultChanged:
		fmt.Fprintf(m.out(), "Would set default project to %q\n", alias)
	case opts.DryRun:
		fmt.Fprintf(m.out(), "Project %q is already configured: %s\n", alias, projectRoot)
	case added:
		fmt.Fprintf(m.out(), "Added project %q: %s\n", alias, projectRoot)
		fmt.Fprintf(m.out(), "Default project: %s\n", cfg.DefaultProject)
	case defaultChanged:
		fmt.Fprintf(m.out(), "Set default project %q: %s\n", alias, projectRoot)
		fmt.Fprintf(m.out(), "Default project: %s\n", cfg.DefaultProject)
	default:
		fmt.Fprintf(m.out(), "Project %q is already configured: %s\n", alias, projectRoot)
	}
	if opts.DryRun {
		fmt.Fprintln(m.out(), "Dry run: no files or configuration changed.")
		return nil
	}
	if added {
		fmt.Fprintln(m.out(), "Restart the bridge to apply the configuration: cake-bot service restart")
	}
	if defaultChanged {
		fmt.Fprintln(m.out(), "The configuration default changed; the running bridge keeps its current project. Use /switch to change it now.")
	}
	return nil
}

func (m ProjectManager) rollbackAdd(configWritten bool, snapshot *hookFilesSnapshot, cause error) error {
	if err := restoreHookFiles(snapshot); err != nil {
		cause = fmt.Errorf("%w; restore hook files: %v", cause, err)
	}
	if configWritten {
		if err := os.Rename(m.Paths.ConfigPath+".bak", m.Paths.ConfigPath); err != nil {
			cause = fmt.Errorf("%w; restore configuration backup %s: %v", cause, m.Paths.ConfigPath+".bak", err)
		}
	}
	return cause
}

// Remove retires one project while the service is stopped, then restarts a
// service that was running. State is cleaned directly so a busy lane cannot
// block a later startup.
func (m ProjectManager) Remove(opts RemoveOptions) error {
	cfg, warnings, err := config.LoadWithWarnings(m.Paths.ConfigPath)
	if err != nil {
		return fmt.Errorf("configuration: %w; run cake-bot setup first", err)
	}
	config.WriteWarnings(m.errOut(), warnings)
	alias := strings.TrimSpace(opts.Alias)
	if alias == "" {
		return errors.New("project alias is required")
	}
	if _, ok := cfg.Projects[alias]; !ok {
		return fmt.Errorf("project %q is not configured", alias)
	}
	if len(cfg.Projects) == 1 {
		return errors.New("cannot remove the last configured project")
	}
	remaining := projectNamesExcept(cfg.Projects, alias)
	newDefault := cfg.DefaultProject
	switch {
	case opts.Default != "":
		if opts.Default == alias {
			return fmt.Errorf("default project %q is the project being removed", opts.Default)
		}
		if _, ok := cfg.Projects[opts.Default]; !ok {
			return fmt.Errorf("default project %q is not configured", opts.Default)
		}
		newDefault = opts.Default
	case newDefault == alias:
		newDefault = remaining[0]
	}

	inspection, err := state.Inspect(cfg.StatePath)
	if err != nil {
		return err
	}
	stateData, stateExists, err := state.Peek(cfg.StatePath)
	if err != nil {
		return err
	}
	if stateExists {
		if work := stateData.ProjectWork(alias); work != "" {
			return fmt.Errorf("project %q still has %s; use /stop %s in Telegram before removing it", alias, work, alias)
		}
	}
	service := m.service()
	installed := service.Installed()
	running := false
	if installed {
		if _, err := service.Status(); err == nil {
			running = true
		}
	}
	if opts.DryRun {
		fmt.Fprintf(m.out(), "Would remove project %q: %s\n", alias, cfg.Projects[alias])
		fmt.Fprintf(m.out(), "Default project: %s\n", newDefault)
		if inspection.Exists {
			if inspection.SchemaVersion != state.CurrentSchemaVersion {
				fmt.Fprintf(m.out(), "State: %s (schema %d; it will be migrated)\n", cfg.StatePath, inspection.SchemaVersion)
			} else {
				fmt.Fprintf(m.out(), "State: %s (schema %d)\n", cfg.StatePath, inspection.SchemaVersion)
			}
		} else {
			fmt.Fprintf(m.out(), "State: %s (missing)\n", cfg.StatePath)
		}
		fmt.Fprintf(m.out(), "Service: installed=%t, running=%t\n", installed, running)
		fmt.Fprintln(m.out(), "Dry run: no configuration or state changed.")
		return nil
	}

	stopped := false
	stateChanged := false
	stateBackup := ""
	restoreState := func() error {
		if stateBackup == "" {
			return nil
		}
		if !stateChanged {
			return removeIfExists(stateBackup)
		}
		return os.Rename(stateBackup, cfg.StatePath)
	}
	rollback := func(err error) error {
		if restoreErr := restoreState(); restoreErr != nil {
			err = fmt.Errorf("%w; restore state backup %s: %v", err, stateBackup, restoreErr)
		}
		if !stopped {
			return err
		}
		if startErr := service.Start(); startErr != nil {
			return fmt.Errorf("%w; also failed to restart the service: %v", err, startErr)
		}
		return err
	}
	if running {
		if err := service.Stop(); err != nil {
			return err
		}
		stopped = true
	}

	topic := int64(0)
	if inspection.Exists {
		stateBackup = cfg.StatePath + ".remove.bak"
		data, err := os.ReadFile(cfg.StatePath)
		if err != nil {
			return rollback(err)
		}
		if err := writeFileAtomic(stateBackup, data, 0600); err != nil {
			return rollback(err)
		}
		store, err := state.Open(cfg.StatePath)
		if err != nil {
			return rollback(err)
		}
		topic = store.Data.Topics[alias]
		if err := store.Data.RemoveProject(alias); err != nil {
			store.Close()
			return rollback(fmt.Errorf("project %q still has %w; use /stop %s in Telegram before removing it", alias, err, alias))
		}
		if store.Data.DefaultLane == "" {
			store.Data.DefaultLane = newDefault
		}
		if err := state.MigrateLanes(&store.Data, remaining, newDefault); err != nil {
			store.Close()
			return rollback(err)
		}
		stateChanged = true
		if err := store.Save(); err != nil {
			store.Close()
			return rollback(err)
		}
		if err := store.Close(); err != nil {
			return rollback(err)
		}
	}

	path := cfg.Projects[alias]
	delete(cfg.Projects, alias)
	cfg.DefaultProject = newDefault
	if err := cfg.Validate(); err != nil {
		return rollback(err)
	}
	if err := backupConfig(m.Paths.ConfigPath); err != nil {
		return rollback(err)
	}
	if err := writeConfig(m.Paths.ConfigPath, cfg); err != nil {
		return rollback(err)
	}
	if stopped {
		if err := service.Start(); err != nil {
			return fmt.Errorf("project removed, but the service did not restart: %w", err)
		}
	}
	fmt.Fprintf(m.out(), "Removed project %q: %s\n", alias, path)
	fmt.Fprintf(m.out(), "Default project: %s\n", newDefault)
	if inspection.Exists {
		fmt.Fprintf(m.out(), "Retired saved bridge state for %q.\n", alias)
	}
	if topic > 0 {
		fmt.Fprintf(m.out(), "Telegram topic %d was left in place; delete it in Telegram if desired.\n", topic)
	}
	fmt.Fprintln(m.out(), "Project files, .cake hook trust, and cake session transcripts were not changed.")
	return nil
}

// List prints configured projects with the default marked by an asterisk.
func (m ProjectManager) List(jsonOut bool) error {
	cfg, warnings, err := config.LoadWithWarnings(m.Paths.ConfigPath)
	if err != nil {
		return fmt.Errorf("configuration: %w; run cake-bot setup first", err)
	}
	config.WriteWarnings(m.errOut(), warnings)
	names := make([]string, 0, len(cfg.Projects))
	for name := range cfg.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	if jsonOut {
		projects := make([]ProjectInfo, 0, len(names))
		for _, name := range names {
			projects = append(projects, ProjectInfo{Alias: name, Path: cfg.Projects[name], Default: name == cfg.DefaultProject})
		}
		encoder := json.NewEncoder(m.out())
		encoder.SetIndent("", "  ")
		return encoder.Encode(projects)
	}
	fmt.Fprintf(m.out(), "config: %s\n", m.Paths.ConfigPath)
	for _, name := range names {
		marker := " "
		if name == cfg.DefaultProject {
			marker = "*"
		}
		fmt.Fprintf(m.out(), "%s %-24s %s\n", marker, name, cfg.Projects[name])
	}
	return nil
}

func (m ProjectManager) resolveCake(candidate string) (string, error) {
	if strings.TrimSpace(candidate) == "" {
		candidate = "cake"
	}
	path, err := m.lookPath()(candidate)
	if err != nil {
		return "", fmt.Errorf("cake executable %q not found: %w", candidate, err)
	}
	return filepath.Abs(path)
}

func validateProjectAlias(alias string) error {
	if !projectAliasPattern.MatchString(alias) {
		return fmt.Errorf("invalid project alias %q; use letters, digits, _ or -", alias)
	}
	if strings.EqualFold(alias, "all") {
		return fmt.Errorf("project alias %q is reserved; /stop all and /resume all use it", alias)
	}
	if strings.HasPrefix(alias, "-") {
		return fmt.Errorf("project alias %q must not start with -", alias)
	}
	return nil
}

func canonicalProjectDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("project %s: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project is not a directory: %s", path)
	}
	return resolved, nil
}

func projectNamesExcept(projects map[string]string, except string) []string {
	names := make([]string, 0, len(projects))
	for name := range projects {
		if name != except {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func backupConfig(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return writeFileAtomic(path+".bak", data, 0600)
}
