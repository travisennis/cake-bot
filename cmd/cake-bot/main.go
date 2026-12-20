package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/travisennis/cake-bot/internal/bridge"
	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/doctor"
	"github.com/travisennis/cake-bot/internal/envfile"
	"github.com/travisennis/cake-bot/internal/logs"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/setup"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func main() {
	if err := run(); err != nil {
		if errors.Is(err, errDoctorFailed) {
			os.Exit(1)
		}
		var usage usageError
		if errors.As(err, &usage) {
			fmt.Fprintf(os.Stderr, "cake-bot: %s\n", usage)
		} else {
			log.Print(err)
		}
		os.Exit(1)
	}
}

var errDoctorFailed = errors.New("doctor found failed checks")

// usageError marks a command-line mistake. main prints it without the log
// timestamp reserved for runtime failures.
type usageError string

func (e usageError) Error() string { return string(e) }

func run() error {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		switch os.Args[1] {
		case "setup":
			return runSetup(os.Args[2:])
		case "migrate":
			return runMigrate(os.Args[2:])
		case "service":
			return runService(os.Args[2:])
		case "project":
			return runProject(os.Args[2:])
		case "logs":
			return runLogs(os.Args[2:])
		case "doctor":
			return runDoctor(os.Args[2:])
		case "version":
			printVersion(os.Stdout, currentBuildVersion())
			return nil
		case "help":
			printUsage(os.Stdout)
			return nil
		default:
			return unknownCommand(os.Args[1], os.Args[2:])
		}
	}
	return runBridge()
}

func runBridge() error {
	flag.Usage = func() {
		printUsage(flag.CommandLine.Output())
		fmt.Fprintln(flag.CommandLine.Output(), "\nBridge flags:")
		flag.PrintDefaults()
	}
	configDir, configDirErr := os.UserConfigDir()
	defaultConfig := ""
	if configDirErr == nil {
		defaultConfig = filepath.Join(configDir, "cake-bot", "config.json")
	}
	path := flag.String("config", defaultConfig, "configuration JSON path")
	check := flag.Bool("check", false, "validate configuration, environment file, and executables without network or model calls")
	checkBot := flag.Bool("check-bot", false, "print bot username and topic capability from getMe; does not poll, send, or run cake")
	showConfig := flag.Bool("show-config", false, "print the resolved non-secret configuration; does not read the token or run cake")
	version := flag.Bool("version", false, "print build version and VCS revision; does not load configuration")
	tokenFile := flag.String("token-file", "", "read bot token from a private file instead of environment")
	discover := flag.Bool("discover-owner", false, "show sender IDs from private messages to your bot; does not run cake")
	flag.Parse()
	if err := unexpectedArgs(flag.CommandLine, `run "cake-bot -help" for bridge flags`); err != nil {
		return err
	}
	if err := validateModes(*check, *checkBot, *discover, *showConfig, *version); err != nil {
		return err
	}
	if *version {
		printVersion(os.Stdout, currentBuildVersion())
		return nil
	}
	if *path == "" {
		if configDirErr != nil {
			return configDirErr
		}
		return errors.New("configuration path is empty; use -config")
	}
	envPath := filepath.Join(filepath.Dir(*path), "env")
	defaultTokenPath := resolveTokenPath(*path, "")
	if *showConfig {
		cfg, warnings, err := config.LoadWithWarnings(*path)
		if err != nil {
			return err
		}
		config.WriteWarnings(os.Stderr, warnings)
		printConfig(os.Stdout, *path, cfg)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	tokenPath := *tokenFile
	if tokenPath == "" && !*check && token == "" {
		if info, err := os.Stat(defaultTokenPath); err == nil && info.Mode().IsRegular() {
			tokenPath = defaultTokenPath
		}
	}
	if tokenPath != "" && !*check {
		f, err := os.Open(tokenPath)
		if err != nil {
			return fmt.Errorf("cannot open bot token file %s: %w", tokenPath, err)
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			f.Close()
			return fmt.Errorf("bot token file %s must be a regular file with mode 0600 or stricter", tokenPath)
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		if err != nil {
			return fmt.Errorf("read bot token file %s: %w", tokenPath, err)
		}
		if len(data) > 4096 {
			return fmt.Errorf("bot token file %s is too large", tokenPath)
		}
		token = strings.TrimSpace(string(data))
		if token == "" {
			return fmt.Errorf("bot token file %s is empty", tokenPath)
		}
	}
	if *checkBot {
		if token == "" {
			return missingTokenError(defaultTokenPath)
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		info, err := telegram.New(token).GetMe(ctx)
		if err != nil {
			return err
		}
		printBotInfo(os.Stdout, info)
		return nil
	}
	if *discover {
		if token == "" {
			return fmt.Errorf("no bot token: set TELEGRAM_BOT_TOKEN or pass -token-file (default %s) locally first", defaultTokenPath)
		}
		fmt.Println("Send /start in a private message to your bot now. Do not run this alongside the bridge.")
		client := telegram.New(token)
		var offset int64
		for {
			updates, err := client.GetUpdates(ctx, offset)
			if err != nil {
				return err
			}
			found := false
			for _, u := range updates {
				if u.UpdateID >= offset {
					offset = u.UpdateID + 1
				}
				if u.Message != nil && u.Message.From != nil && u.Message.Chat.Type == "private" {
					fmt.Printf("Private message sender ID: %d\n", u.Message.From.ID)
					found = true
				}
			}
			if found {
				fmt.Println("Use your own sender ID as owner_id. Pending messages remain available to the bridge.")
				return nil
			}
		}
	}
	cfg, warnings, err := config.LoadWithWarnings(*path)
	if err != nil {
		return err
	}
	config.WriteWarnings(os.Stderr, warnings)
	envEntries, envExists, err := envfile.Load(envPath)
	if err != nil {
		return fmt.Errorf("environment file: %w", err)
	}
	binary, err := exec.LookPath(cfg.CakeBinary)
	if err != nil {
		return fmt.Errorf("cake executable %q not found: %w; run cake-bot setup -cake /path/to/cake", cfg.CakeBinary, err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return err
	}
	cfg.CakeBinary = binary
	if *check {
		fmt.Printf("Configuration valid: %d projects, default %s, cake %s\n", len(cfg.Projects), cfg.DefaultProject, binary)
		if envExists {
			fmt.Printf("Environment: %s (%d variables)\n", envPath, len(envEntries))
		} else {
			fmt.Printf("Environment: %s (missing; optional if cake gets its keys elsewhere)\n", envPath)
		}
		return nil
	}
	if token == "" {
		return missingTokenError(defaultTokenPath)
	}
	store, err := state.Open(cfg.StatePath)
	if err != nil {
		return err
	}
	defer store.Close()
	baseEnv := envfile.Merge(os.Environ(), envEntries)
	runtime := runner.NewRuntime(binary, baseEnv, []string{bridge.AttachmentsDir(cfg.StatePath)})
	runtime.MaxResident = cfg.Lanes.MaxResidentOwners
	runtime.Logf = log.Printf
	service := bridge.Bridge{Config: cfg, Store: store, Telegram: telegram.New(token), Runner: runtime, EnvPath: envPath}
	log.Printf("cake-bot ready; project %s", cfg.DefaultProject)
	return service.Run(ctx)
}

func missingTokenError(defaultPath string) error {
	return fmt.Errorf("no bot token: set TELEGRAM_BOT_TOKEN or pass -token-file (default %s)", defaultPath)
}

// resolveTokenPath uses an explicit token file or the default beside the
// configuration, matching the bridge and doctor.
func resolveTokenPath(configPath, tokenFile string) string {
	if tokenFile != "" {
		return tokenFile
	}
	return filepath.Join(filepath.Dir(configPath), "bot-token")
}

func printBotInfo(w io.Writer, info telegram.BotInfo) {
	fmt.Fprintf(w, "username: %s\nhas_topics_enabled: %t\nallows_users_to_create_topics: %t\n", info.Username, info.HasTopicsEnabled, info.AllowsUsersToCreateTopics)
}

func printConfig(w io.Writer, path string, cfg config.Config) {
	fmt.Fprintf(w, "config: %s\nprojects:\n", path)
	names := make([]string, 0, len(cfg.Projects))
	for name := range cfg.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(w, "  %s: %s\n", name, cfg.Projects[name])
	}
	fmt.Fprintf(w, "default_project: %s (initial selection)\n", cfg.DefaultProject)
	fmt.Fprintf(w, "cake_binary: %s\n", cfg.CakeBinary)
	fmt.Fprintf(w, "environment_file: %s\n", filepath.Join(filepath.Dir(path), "env"))
	fmt.Fprintf(w, "state_path: %s\n", cfg.StatePath)
	fmt.Fprintf(w, "lanes:\n  max_concurrent: %d\n  max_pending_per_project: %d\n  max_resident_owners: %d\n  coalesce: %t\n", cfg.Lanes.MaxConcurrent, cfg.Lanes.MaxPendingPerProject, cfg.Lanes.MaxResidentOwners, cfg.Lanes.Coalesce)
	fmt.Fprintf(w, "routing:\n  topics: %s\n  reply: %t\n  prefix: %t\n", cfg.Routing.Topics, cfg.Routing.Reply, cfg.Routing.Prefix)
	fmt.Fprintf(w, "telegram:\n  format: %s\n", cfg.Telegram.Format)
	fmt.Fprintf(w, "telemetry:\n  footer: %t\n", cfg.Telemetry.Footer)
}

func validateModes(check, checkBot, discover, showConfig, version bool) error {
	modes := 0
	for _, enabled := range []bool{check, checkBot, discover, showConfig, version} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("use only one of -check, -check-bot, -discover-owner, -show-config, or -version")
	}
	return nil
}

// binaryVersion is injected by the release build with -X. Local builds fall
// back to Go's embedded module version and VCS metadata.
var binaryVersion = ""

type buildVersion struct {
	Version  string
	Revision string
	Modified string
}

func currentBuildVersion() buildVersion {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		v := buildVersion{Version: "unknown", Revision: "unknown", Modified: "unknown"}
		if binaryVersion != "" {
			v.Version = binaryVersion
		}
		return v
	}
	v := buildVersionFrom(info)
	if binaryVersion != "" {
		v.Version = binaryVersion
	}
	return v
}

func buildVersionFrom(info *debug.BuildInfo) buildVersion {
	v := buildVersion{Version: "unknown", Revision: "unknown", Modified: "unknown"}
	if info == nil {
		return v
	}
	if info.Main.Version != "" {
		v.Version = info.Main.Version
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			if setting.Value != "" {
				v.Revision = setting.Value
			}
		case "vcs.modified":
			if setting.Value != "" {
				v.Modified = setting.Value
			}
		}
	}
	return v
}

func printVersion(w io.Writer, v buildVersion) {
	fmt.Fprintf(w, "version: %s\nrevision: %s\nmodified: %s\n", v.Version, v.Revision, v.Modified)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  cake-bot [flags]          run the bridge
  cake-bot setup [flags]    configure the bridge and install its service
  cake-bot migrate [flags]  upgrade an existing cake-telegram installation
  cake-bot service <install|uninstall|start|stop|restart|status>
  cake-bot project <add|remove|list> [flags]
  cake-bot logs [flags]     tail the installed service log
  cake-bot doctor [flags]   validate an installed bridge (offline by default)
  cake-bot version          print the build version

Run "cake-bot -help" for bridge flags, or "cake-bot setup -help" for setup flags.`)
}

var commandNames = []string{"doctor", "help", "logs", "migrate", "project", "service", "setup", "version"}

func unknownCommand(name string, args []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "unknown command %q", name)
	suggestion := suggest(name, commandNames)
	if suggestion != "" {
		fmt.Fprintf(&b, "; did you mean %q?", suggestion)
	}
	if suggestion == "logs" {
		if n, ok := requestedLogLines(args); ok {
			fmt.Fprintf(&b, "\n\nTo show the last %d lines of the service log:\n  cake-bot logs -n %d", n, n)
		} else {
			b.WriteString("\n\nTo show the service log:\n  cake-bot logs")
		}
	}
	b.WriteString("\n\nRun \"cake-bot help\" for the command list.")
	return usageError(b.String())
}

// requestedLogLines recognizes tail-style arguments such as -15 in a command
// that was meant for logs.
func requestedLogLines(args []string) (int, bool) {
	for i, arg := range args {
		if arg == "-n" || arg == "--n" {
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil && n >= 0 {
					return n, true
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "-n=") || strings.HasPrefix(arg, "--n=") {
			if n, err := strconv.Atoi(arg[strings.Index(arg, "=")+1:]); err == nil && n >= 0 {
				return n, true
			}
			continue
		}
		if len(arg) > 1 && arg[0] == '-' && arg[1] != '-' {
			if n, err := strconv.Atoi(arg[1:]); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// expandTailStyle accepts the familiar "tail -15" spelling as "-n 15".
func expandTailStyle(args []string) []string {
	expanded := make([]string, 0, len(args)+1)
	for i, arg := range args {
		if len(arg) > 1 && arg[0] == '-' && arg[1] != '-' {
			if n, err := strconv.Atoi(arg[1:]); err == nil && n >= 0 {
				if i == 0 || (args[i-1] != "-n" && args[i-1] != "--n") {
					expanded = append(expanded, "-n", strconv.Itoa(n))
					continue
				}
			}
		}
		expanded = append(expanded, arg)
	}
	return expanded
}

func suggest(name string, candidates []string) string {
	for _, candidate := range candidates {
		if len(name) >= 3 && strings.HasPrefix(candidate, name) {
			return candidate
		}
	}
	best, bestDistance := "", 3
	for _, candidate := range candidates {
		if distance := editDistance(name, candidate); distance < bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	if bestDistance <= 2 {
		return best
	}
	return ""
}

func editDistance(a, b string) int {
	if len(a) > len(b) {
		a, b = b, a
	}
	previous := make([]int, len(a)+1)
	current := make([]int, len(a)+1)
	for i := range previous {
		previous[i] = i
	}
	for j := 1; j <= len(b); j++ {
		current[0] = j
		for i := 1; i <= len(a); i++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			current[i] = min(previous[i]+1, current[i-1]+1, previous[i-1]+cost)
		}
		previous, current = current, previous
	}
	return previous[len(a)]
}

func unexpectedArgs(fs *flag.FlagSet, hint string) error {
	args := fs.Args()
	if len(args) == 0 {
		return nil
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = strconv.Quote(arg)
	}
	return usageError(fmt.Sprintf("unexpected arguments: %s; %s", strings.Join(quoted, " "), hint))
}

func runSetup(args []string) error {
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	configPath := fs.String("config", paths.ConfigPath, "configuration JSON path")
	tokenPath := fs.String("token-file", "", "private bot token file; defaults to the file beside the configuration")
	ownerID := fs.Int64("owner-id", 0, "Telegram numeric user ID; discover with /start when omitted")
	defaultProject := fs.String("default-project", "", "default project alias (first project when omitted)")
	cakeBinary := fs.String("cake", "", "cake executable name or path (resolved with PATH)")
	installService := fs.Bool("service", true, "install and start the background service")
	force := fs.Bool("force", false, "rewrite an existing configuration")
	keepOldBinary := fs.Bool("keep-old-binary", false, "keep an old cake-telegram binary after migration")
	var projects projectFlags
	fs.Var(&projects, "project", "project alias=path; repeat for multiple projects (defaults to the current directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err.Error())
	}
	if err := unexpectedArgs(fs, `run "cake-bot setup -help" for setup flags`); err != nil {
		return err
	}
	paths, err = paths.ForConfig(*configPath)
	if err != nil {
		return err
	}
	paths.TokenPath = resolveTokenPath(paths.ConfigPath, *tokenPath)
	deps := setup.Deps{
		Out:        os.Stdout,
		In:         os.Stdin,
		LookPath:   exec.LookPath,
		Getenv:     os.Getenv,
		Getwd:      os.Getwd,
		Executable: stableExecutable,
		ReadSecret: func(prompt string) (string, error) {
			return readSecret(os.Stdin, os.Stdout, prompt)
		},
		Telegram: setupTelegram{out: os.Stdout},
		Commands: setup.ExecCommands{},
	}
	return setup.Run(setup.Options{
		Paths:           paths,
		OwnerID:         *ownerID,
		Projects:        []setup.Project(projects),
		DefaultProject:  *defaultProject,
		CakeBinary:      *cakeBinary,
		Service:         *installService,
		Force:           *force,
		RemoveOldBinary: !*keepOldBinary,
	}, deps)
}

func runMigrate(args []string) error {
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	dryRun := fs.Bool("dry-run", false, "show what would change without changing it")
	keepOldBinary := fs.Bool("keep-old-binary", false, "keep the old cake-telegram executable")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err.Error())
	}
	if err := unexpectedArgs(fs, `run "cake-bot migrate -help" for migrate flags`); err != nil {
		return err
	}
	migrated, err := setup.Migrate(setup.MigrateOptions{
		Paths:    paths,
		Commands: setup.ExecCommands{},
		Out:      os.Stdout,
		DryRun:   *dryRun,
	})
	if err != nil {
		return err
	}
	if migrated && !*dryRun && !*keepOldBinary {
		if err := setup.RemoveLegacyBinaries(paths, os.Stdout); err != nil {
			return err
		}
	}
	if migrated && !*dryRun {
		fmt.Println("Next: run cake-bot setup to install the renamed service.")
	}
	return nil
}

func runDoctor(args []string) error {
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	configPath := fs.String("config", paths.ConfigPath, "configuration JSON path")
	tokenPath := fs.String("token-file", "", "private bot token file; defaults to the file beside the configuration unless TELEGRAM_BOT_TOKEN is set")
	jsonOut := fs.Bool("json", false, "print the report as JSON")
	network := fs.Bool("network", false, "also call Telegram getMe to check bot identity (network)")
	runHooks := fs.Bool("run-hooks", false, "execute installed project hooks with a sample prompt event (runs project code)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err.Error())
	}
	if err := unexpectedArgs(fs, `run "cake-bot doctor -help" for doctor flags`); err != nil {
		return err
	}
	paths, err = paths.ForConfig(*configPath)
	if err != nil {
		return err
	}
	report := doctor.Run(doctor.Options{
		Paths:     paths,
		TokenFile: *tokenPath,
		Getenv:    os.Getenv,
		LookPath:  exec.LookPath,
		Commands:  setup.ExecCommands{},
		UID:       os.Getuid(),
		Network:   *network,
		RunHooks:  *runHooks,
	})
	if *jsonOut {
		err = doctor.WriteJSON(os.Stdout, report)
	} else {
		err = doctor.WriteText(os.Stdout, report)
	}
	if err != nil {
		return err
	}
	if report.Failed() {
		return errDoctorFailed
	}
	return nil
}

func isHelpArg(arg string) bool {
	return arg == "-help" || arg == "--help" || arg == "-h"
}

func printServiceUsage() {
	fmt.Fprintln(os.Stdout, "usage: cake-bot service <install|uninstall|start|stop|restart|status> [flags]")
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	fs.String("config", "", "configuration JSON path")
	fs.String("token-file", "", "private bot token file")
	fs.PrintDefaults()
}

func runService(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		printServiceUsage()
		return nil
	}
	if len(args) == 0 {
		return usageError("service requires install, uninstall, start, stop, restart, or status")
	}
	action := args[0]
	switch action {
	case "install", "uninstall", "start", "stop", "restart", "status":
	default:
		if suggestion := suggest(action, []string{"install", "restart", "start", "status", "stop", "uninstall"}); suggestion != "" {
			return usageError(fmt.Sprintf("unknown service action %q; did you mean %q? use install, uninstall, start, stop, restart, or status", action, suggestion))
		}
		return usageError(fmt.Sprintf("unknown service action %q; use install, uninstall, start, stop, restart, or status", action))
	}
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("service "+action, flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	configPath := fs.String("config", paths.ConfigPath, "configuration JSON path")
	tokenPath := fs.String("token-file", "", "private bot token file; defaults to the file beside the configuration")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err.Error())
	}
	if err := unexpectedArgs(fs, `run "cake-bot service -help" for service flags`); err != nil {
		return err
	}
	paths, err = paths.ForConfig(*configPath)
	if err != nil {
		return err
	}
	paths.TokenPath = resolveTokenPath(paths.ConfigPath, *tokenPath)
	service := setup.Service{
		Paths:    paths,
		Commands: setup.ExecCommands{},
		Out:      os.Stdout,
		PATH:     os.Getenv("PATH"),
		UID:      os.Getuid(),
	}
	switch action {
	case "install":
		binary, err := stableExecutable()
		if err != nil {
			return err
		}
		return service.Install(binary, paths.ConfigPath, paths.TokenPath)
	case "uninstall":
		return service.Uninstall()
	case "start":
		return service.Start()
	case "stop":
		return service.Stop()
	case "restart":
		return service.Restart()
	default:
		out, err := service.Status()
		if len(out) > 0 {
			os.Stdout.Write(out)
			if out[len(out)-1] != '\n' {
				fmt.Println()
			}
		}
		return err
	}
}

func reorderFlags(fs *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			name := strings.TrimLeft(arg, "-")
			if equal := strings.IndexByte(name, '='); equal >= 0 {
				name = name[:equal]
			}
			flags = append(flags, arg)
			f := fs.Lookup(name)
			if f != nil && !isBoolFlag(f) && !strings.Contains(arg, "=") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positionals = append(positionals, arg)
	}
	return append(flags, positionals...)
}

func isBoolFlag(f *flag.Flag) bool {
	value, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && value.IsBoolFlag()
}

func printProjectUsage() {
	fmt.Fprintln(os.Stdout, "usage: cake-bot project <add|remove|list> [flags]")
	fmt.Fprintln(os.Stdout, "  add     register a project; -hook installs the interaction hook")
	fmt.Fprintln(os.Stdout, "  remove  retire a project and its saved bridge state")
	fmt.Fprintln(os.Stdout, "  list    print configured projects")
	fmt.Fprintln(os.Stdout, `run "cake-bot project <action> -help" for action flags`)
}

func runProject(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		printProjectUsage()
		return nil
	}
	if len(args) == 0 {
		return usageError("project requires add, remove, or list")
	}
	action := args[0]
	switch action {
	case "add", "remove", "list":
	default:
		if suggestion := suggest(action, []string{"add", "list", "remove"}); suggestion != "" {
			return usageError(fmt.Sprintf("unknown project action %q; did you mean %q? use add, remove, or list", action, suggestion))
		}
		return usageError(fmt.Sprintf("unknown project action %q; use add, remove, or list", action))
	}
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("project "+action, flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	configPath := fs.String("config", paths.ConfigPath, "configuration JSON path")
	manager := setup.ProjectManager{
		Paths:       paths,
		Out:         os.Stdout,
		Err:         os.Stderr,
		Getwd:       os.Getwd,
		LookPath:    exec.LookPath,
		Commands:    setup.ExecCommands{},
		DirCommands: setup.ExecDirCommands{},
		UID:         os.Getuid(),
		PathEnv:     os.Getenv("PATH"),
	}
	switch action {
	case "add":
		alias := fs.String("alias", "", "project alias (defaults to the directory basename)")
		makeDefault := fs.Bool("default", false, "make this the configuration default project")
		hook := fs.Bool("hook", false, "install and trust the Telegram interaction hook")
		trust := fs.Bool("trust", false, "replace an untrusted or changed project snapshot when used with -hook")
		dryRun := fs.Bool("dry-run", false, "show planned changes without writing")
		if err := fs.Parse(reorderFlags(fs, args[1:])); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return usageError(err.Error())
		}
		if fs.NArg() > 1 {
			return unexpectedArgs(fs, `run "cake-bot project add -help" for flags`)
		}
		directory := ""
		if fs.NArg() == 1 {
			directory = fs.Arg(0)
		}
		paths.ConfigPath = *configPath
		manager.Paths = paths
		return manager.Add(setup.AddOptions{
			Directory: directory,
			Alias:     *alias,
			Default:   *makeDefault,
			Hook:      *hook,
			Trust:     *trust,
			DryRun:    *dryRun,
		})
	case "remove":
		makeDefault := fs.String("default", "", "default project to use when removing the current default")
		dryRun := fs.Bool("dry-run", false, "show planned changes without writing")
		if err := fs.Parse(reorderFlags(fs, args[1:])); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return usageError(err.Error())
		}
		if fs.NArg() != 1 {
			return usageError(`project remove requires one alias: cake-bot project remove <alias>`)
		}
		paths.ConfigPath = *configPath
		manager.Paths = paths
		return manager.Remove(setup.RemoveOptions{Alias: fs.Arg(0), Default: *makeDefault, DryRun: *dryRun})
	default:
		jsonOut := fs.Bool("json", false, "print a stable JSON array")
		if err := fs.Parse(reorderFlags(fs, args[1:])); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return usageError(err.Error())
		}
		if err := unexpectedArgs(fs, `run "cake-bot project list -help" for flags`); err != nil {
			return err
		}
		paths.ConfigPath = *configPath
		manager.Paths = paths
		return manager.List(*jsonOut)
	}
}

func runLogs(args []string) error {
	paths, err := setup.DefaultPaths()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	configPath := fs.String("config", paths.ConfigPath, "configuration JSON path")
	lines := fs.Int("n", 100, "number of recent log lines")
	var follow bool
	fs.BoolVar(&follow, "follow", false, "stream new lines until interrupted")
	fs.BoolVar(&follow, "f", false, "alias for -follow")
	if err := fs.Parse(expandTailStyle(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err.Error())
	}
	if err := unexpectedArgs(fs, `run "cake-bot logs -help" for logs flags`); err != nil {
		return err
	}
	paths, err = paths.ForConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return logs.Run(ctx, logs.Options{
		Paths:  paths,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Lines:  *lines,
		Follow: follow,
	}, logs.ExecRunner{})
}

type projectFlags []setup.Project

func (p *projectFlags) String() string {
	parts := make([]string, 0, len(*p))
	for _, project := range *p {
		parts = append(parts, project.Alias+"="+project.Path)
	}
	return strings.Join(parts, ",")
}

func (p *projectFlags) Set(value string) error {
	alias, path := "", value
	if i := strings.Index(value, "="); i >= 0 {
		alias, path = value[:i], value[i+1:]
	}
	if strings.TrimSpace(path) == "" {
		return errors.New("project must be alias=path or path")
	}
	*p = append(*p, setup.Project{Alias: strings.TrimSpace(alias), Path: path})
	return nil
}

type setupTelegram struct {
	out io.Writer
}

func (s setupTelegram) VerifyToken(token string) (telegram.BotInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return telegram.New(token).GetMe(ctx)
}

func (s setupTelegram) DiscoverOwner(token string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := telegram.New(token)
	seen := make(map[int64]bool)
	for {
		updates, err := client.GetUpdates(ctx, 0)
		if err != nil {
			if ctx.Err() != nil {
				return 0, errors.New("no private /start message received before the timeout; rerun with -owner-id")
			}
			return 0, err
		}
		for _, update := range updates {
			if update.Message != nil && update.Message.From != nil && update.Message.Chat.Type == "private" {
				seen[update.Message.From.ID] = true
			}
		}
		switch {
		case len(seen) == 1:
			for id := range seen {
				return id, nil
			}
		case len(seen) > 1:
			ids := make([]int64, 0, len(seen))
			for id := range seen {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			return 0, fmt.Errorf("multiple private senders found (%v); rerun with -owner-id", ids)
		}
	}
}

func stableExecutable() (string, error) {
	arg := os.Args[0]
	if strings.ContainsRune(arg, os.PathSeparator) {
		return filepath.Abs(arg)
	}
	return exec.LookPath(arg)
}

func readSecret(in io.Reader, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	if file, ok := in.(*os.File); ok {
		if info, err := file.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			off := exec.Command("stty", "-echo")
			off.Stdin = file
			if err := off.Run(); err == nil {
				defer func() {
					on := exec.Command("stty", "echo")
					on.Stdin = file
					_ = on.Run()
				}()
			}
		}
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	fmt.Fprintln(out)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
