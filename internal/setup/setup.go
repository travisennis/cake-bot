package setup

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/envfile"
	"github.com/travisennis/cake-bot/internal/telegram"
	"github.com/travisennis/cake-bot/internal/tokenfile"
)

// Project is one alias and directory written to the configuration.
type Project struct {
	Alias string
	Path  string
}

// Telegram is the setup-only Telegram surface. Tests substitute fakes.
type Telegram interface {
	VerifyToken(token string) (telegram.BotInfo, error)
	DiscoverOwner(token string) (int64, error)
}

// Options are the user's setup choices.
type Options struct {
	Paths           Paths
	OwnerID         int64
	Projects        []Project
	DefaultProject  string
	CakeBinary      string
	Service         bool
	Force           bool
	RemoveOldBinary bool
}

// Deps supplies host and test seams.
type Deps struct {
	Out        io.Writer
	In         io.Reader
	LookPath   func(string) (string, error)
	Getenv     func(string) string
	Getwd      func() (string, error)
	Executable func() (string, error)
	ReadSecret func(prompt string) (string, error)
	Telegram   Telegram
	Commands   Commands
}

// Run performs first-time setup or repairs the service for an existing setup.
// It never starts a real Telegram poll; discovery is delegated to Telegram.
func Run(opts Options, deps Deps) error {
	if deps.Out == nil {
		deps.Out = io.Discard
	}
	if deps.In == nil {
		deps.In = strings.NewReader("")
	}
	if deps.LookPath == nil {
		deps.LookPath = exec.LookPath
	}
	if deps.Getenv == nil {
		deps.Getenv = os.Getenv
	}
	if deps.Getwd == nil {
		deps.Getwd = os.Getwd
	}
	if deps.Executable == nil {
		deps.Executable = defaultExecutable
	}
	if deps.Commands == nil {
		deps.Commands = ExecCommands{}
	}
	if err := os.MkdirAll(opts.Paths.ConfigDir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(opts.Paths.ConfigDir, 0700); err != nil {
		return err
	}

	migrated := false
	if opts.Paths.UsesDefaultConfigLocation() {
		if legacy, err := os.Stat(opts.Paths.LegacyDir); err == nil && legacy.IsDir() {
			empty, err := dirMissingOrEmpty(opts.Paths.ConfigDir)
			if err != nil {
				return err
			}
			if empty {
				migrated, err = Migrate(MigrateOptions{Paths: opts.Paths, Commands: deps.Commands, Out: deps.Out})
				if err != nil {
					return err
				}
			} else {
				fmt.Fprintf(deps.Out, "Found %s but %s is not empty; leaving the old data untouched\n", opts.Paths.LegacyDir, opts.Paths.ConfigDir)
			}
		}
	}
	configExists := fileExists(opts.Paths.ConfigPath)
	if configExists && !opts.Force {
		cfg, warnings, err := config.LoadWithWarnings(opts.Paths.ConfigPath)
		if err != nil {
			return fmt.Errorf("existing configuration is invalid: %w", err)
		}
		config.WriteWarnings(deps.Out, warnings)
		fmt.Fprintf(deps.Out, "Configuration already exists: %s\n", opts.Paths.ConfigPath)
		fmt.Fprintf(deps.Out, "Owner %d, %d project(s), default %s\n", cfg.OwnerID, len(cfg.Projects), cfg.DefaultProject)
		if strings.TrimSpace(opts.CakeBinary) != "" {
			resolved, err := resolveCakeBinary(opts.CakeBinary, deps)
			if err != nil {
				return err
			}
			if resolved != cfg.CakeBinary {
				cfg.CakeBinary = resolved
				if err := writeConfig(opts.Paths.ConfigPath, cfg); err != nil {
					return err
				}
				fmt.Fprintf(deps.Out, "Updated cake executable: %s\n", resolved)
			}
		}
		if _, err := resolveCakeBinary(cfg.CakeBinary, deps); err != nil {
			return fmt.Errorf("existing configuration is not runnable: %w; rerun with -cake /path/to/cake", err)
		}
		if err := ensureEnvFile(opts.Paths.EnvPath(), deps.Out); err != nil {
			return err
		}
		if err := reportEnvironment(deps.Out, opts.Paths.EnvPath()); err != nil {
			return err
		}
		if err := ensureExistingToken(opts.Paths.TokenPath, deps); err != nil {
			return err
		}
		if opts.Service {
			if err := installService(opts.Paths, deps); err != nil {
				return err
			}
		}
		if migrated && opts.RemoveOldBinary {
			if err := RemoveLegacyBinaries(opts.Paths, deps.Out); err != nil {
				return err
			}
		}
		printNext(deps.Out, cfg, opts.Paths, opts.Service)
		return nil
	}
	if deps.Telegram == nil {
		return errors.New("setup requires Telegram verification")
	}

	token, err := obtainToken(opts.Paths.TokenPath, deps)
	if err != nil {
		return err
	}
	info, err := deps.Telegram.VerifyToken(token)
	if err != nil {
		return fmt.Errorf("verify bot token: %w", err)
	}
	if info.Username != "" {
		fmt.Fprintf(deps.Out, "Bot: @%s\n", info.Username)
	}
	ownerID := opts.OwnerID
	if ownerID <= 0 {
		fmt.Fprintln(deps.Out, "Open your bot in Telegram and send /start.")
		ownerID, err = deps.Telegram.DiscoverOwner(token)
		if err != nil {
			return err
		}
	}
	if ownerID <= 0 {
		return errors.New("owner ID was not discovered; use -owner-id")
	}
	projects, defaultProject, err := resolveProjects(opts, deps)
	if err != nil {
		return err
	}
	cakeBinary, err := resolveCakeBinary(opts.CakeBinary, deps)
	if err != nil {
		return err
	}
	topics := "off"
	if info.HasTopicsEnabled && len(projects) > 1 {
		topics = "auto"
	}
	cfg := config.Config{
		OwnerID:        ownerID,
		Projects:       projects,
		DefaultProject: defaultProject,
		CakeBinary:     cakeBinary,
		StatePath:      opts.Paths.StatePath,
		Lanes:          config.Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, MaxResidentOwners: 4, Coalesce: true},
		Routing:        config.Routing{Topics: topics, Reply: true, Prefix: true},
		Telemetry:      config.Telemetry{Footer: true},
		Telegram:       config.Telegram{Format: "html"},
	}
	if err := writeFileAtomic(opts.Paths.TokenPath, []byte(token), 0600); err != nil {
		return fmt.Errorf("write bot token: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writeFileAtomic(opts.Paths.ConfigPath, data, 0600); err != nil {
		return err
	}
	loaded, err := config.Load(opts.Paths.ConfigPath)
	if err != nil {
		return fmt.Errorf("validate new configuration: %w", err)
	}
	if err := ensureEnvFile(opts.Paths.EnvPath(), deps.Out); err != nil {
		return err
	}
	if err := reportEnvironment(deps.Out, opts.Paths.EnvPath()); err != nil {
		return err
	}
	if opts.Service {
		if err := installService(opts.Paths, deps); err != nil {
			return err
		}
	}
	if migrated && opts.RemoveOldBinary {
		if err := RemoveLegacyBinaries(opts.Paths, deps.Out); err != nil {
			return err
		}
	}
	printNext(deps.Out, loaded, opts.Paths, opts.Service)
	return nil
}

func obtainToken(path string, deps Deps) (string, error) {
	token, _, err := tokenfile.Read(path)
	if err == nil {
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if raw := deps.Getenv("TELEGRAM_BOT_TOKEN"); strings.TrimSpace(raw) != "" {
		return tokenfile.Normalize(raw)
	}
	var raw string
	if deps.ReadSecret != nil {
		raw, err = deps.ReadSecret("Bot token: ")
	} else {
		raw, err = readLine(deps.In, deps.Out, "Bot token: ")
	}
	if err != nil {
		return "", err
	}
	return tokenfile.Normalize(raw)
}

func ensureExistingToken(path string, deps Deps) error {
	_, _, err := tokenfile.Read(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("bot token is not ready: %w; fix the token file or pass -token-file", err)
	}
	raw := deps.Getenv("TELEGRAM_BOT_TOKEN")
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("bot token file %s is missing; pass -token-file or set TELEGRAM_BOT_TOKEN", path)
	}
	token, err := tokenfile.Normalize(raw)
	if err != nil {
		return fmt.Errorf("TELEGRAM_BOT_TOKEN: %w", err)
	}
	if err := writeFileAtomic(path, []byte(token), 0600); err != nil {
		return fmt.Errorf("write bot token: %w", err)
	}
	fmt.Fprintf(deps.Out, "Wrote bot token to %s (mode 0600)\n", path)
	return nil
}

func resolveProjects(opts Options, deps Deps) (map[string]string, string, error) {
	list := opts.Projects
	if len(list) == 0 {
		wd, err := deps.Getwd()
		if err != nil {
			return nil, "", err
		}
		list = []Project{{Path: wd}}
	}
	projects := make(map[string]string, len(list))
	order := make([]string, 0, len(list))
	for _, project := range list {
		if strings.TrimSpace(project.Path) == "" {
			return nil, "", errors.New("project path is empty")
		}
		path, err := filepath.Abs(project.Path)
		if err != nil {
			return nil, "", err
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, "", fmt.Errorf("project %s: %w", project.Path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, "", err
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("project is not a directory: %s", project.Path)
		}
		alias := project.Alias
		if alias == "" {
			alias = sanitizeAlias(filepath.Base(resolved))
		}
		if err := config.ValidateProjectAlias(alias); err != nil {
			return nil, "", err
		}
		if _, exists := projects[alias]; exists {
			return nil, "", fmt.Errorf("duplicate project alias %q", alias)
		}
		for _, existing := range order {
			if strings.EqualFold(existing, alias) {
				return nil, "", fmt.Errorf("project aliases %q and %q differ only by case", existing, alias)
			}
			if projects[existing] == resolved {
				return nil, "", fmt.Errorf("project aliases %q and %q resolve to the same directory %s", existing, alias, resolved)
			}
		}
		projects[alias] = resolved
		order = append(order, alias)
	}
	defaultProject := opts.DefaultProject
	if defaultProject == "" {
		defaultProject = order[0]
	}
	if _, ok := projects[defaultProject]; !ok {
		return nil, "", fmt.Errorf("default project %q is not configured", defaultProject)
	}
	return projects, defaultProject, nil
}

func resolveCakeBinary(candidate string, deps Deps) (string, error) {
	return resolveExecutable("cake", candidate, "install cake or pass -cake", deps)
}

func resolveExecutable(name, candidate, hint string, deps Deps) (string, error) {
	if strings.TrimSpace(candidate) == "" {
		candidate = name
	}
	path, err := deps.LookPath(candidate)
	if err != nil {
		return "", fmt.Errorf("%s executable %q not found; %s", name, candidate, hint)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func writeConfig(path string, cfg config.Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0600)
}

func installService(paths Paths, deps Deps) error {
	binary, err := deps.Executable()
	if err != nil {
		return err
	}
	service := Service{
		Paths:    paths,
		Commands: deps.Commands,
		Out:      deps.Out,
		PATH:     deps.Getenv("PATH"),
		UID:      os.Getuid(),
	}
	return service.Install(binary, paths.ConfigPath, paths.TokenPath)
}

func printNext(out io.Writer, cfg config.Config, paths Paths, service bool) {
	fmt.Fprintf(out, "Config: %s\n", paths.ConfigPath)
	fmt.Fprintf(out, "Token:  %s\n", paths.TokenPath)
	fmt.Fprintf(out, "Env:    %s\n", paths.EnvPath())
	fmt.Fprintf(out, "State:  %s\n", cfg.StatePath)
	if service {
		switch paths.Goos {
		case "darwin":
			fmt.Fprintf(out, "Service: %s\n", paths.Label)
		case "linux":
			fmt.Fprintln(out, "Service: cake-bot.service")
		}
	} else {
		fmt.Fprintln(out, "Service: not installed (run cake-bot service install later)")
		fmt.Fprintf(out, "Run: cake-bot -config %q -token-file %q\n", paths.ConfigPath, paths.TokenPath)
	}
	fmt.Fprintf(out, "Verify: cake-bot -check -config %q\n", paths.ConfigPath)
	fmt.Fprintf(out, "        cake-bot -check-bot -token-file %q\n", paths.TokenPath)
	fmt.Fprintln(out, "Open your bot in Telegram and send /status.")
}

const envTemplate = `# cake-bot service environment
# Loaded into cake; not into the bridge or its bot token.
# Keep this file at mode 0600. Add one KEY=VALUE per line.
# Example:
# OPENCODE_ZEN_API_TOKEN=...
`

func ensureEnvFile(path string, out io.Writer) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := writeFileAtomic(path, []byte(envTemplate), 0600); err != nil {
			return fmt.Errorf("create environment file: %w", err)
		}
		fmt.Fprintf(out, "Created environment file %s (mode 0600)\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("environment file is a symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("environment file is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(path, 0600); err != nil {
			return fmt.Errorf("secure environment file: %w", err)
		}
		fmt.Fprintf(out, "Secured environment file %s (mode 0600)\n", path)
	}
	if info.Size() == 0 {
		if err := writeFileAtomic(path, []byte(envTemplate), 0600); err != nil {
			return fmt.Errorf("initialize environment file: %w", err)
		}
	}
	return nil
}

func reportEnvironment(out io.Writer, path string) error {
	entries, exists, err := envfile.Load(path)
	if err != nil {
		return fmt.Errorf("environment file: %w", err)
	}
	switch {
	case !exists:
		fmt.Fprintf(out, "Environment: %s (missing)\n", path)
	case len(entries) == 0:
		fmt.Fprintf(out, "Environment: %s (empty; add provider keys cake reads from the environment)\n", path)
	default:
		fmt.Fprintf(out, "Environment: %s (%d variable(s))\n", path, len(entries))
	}
	return nil
}

func sanitizeAlias(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	alias := strings.Trim(b.String(), "-")
	if alias == "" {
		return "project"
	}
	return alias
}

func readLine(in io.Reader, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func defaultExecutable() (string, error) {
	arg := os.Args[0]
	if strings.ContainsRune(arg, os.PathSeparator) {
		return filepath.Abs(arg)
	}
	return exec.LookPath(arg)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func dirMissingOrEmpty(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("path is not a directory: %s", path)
	}
	return dirIsEmpty(path)
}
