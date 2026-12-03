package main

import (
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
	"strings"
	"syscall"
	"time"

	"github.com/travisennis/cake-bot/internal/bridge"
	"github.com/travisennis/cake-bot/internal/compact"
	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	configDir, configDirErr := os.UserConfigDir()
	defaultConfig := ""
	if configDirErr == nil {
		defaultConfig = filepath.Join(configDir, "cake-bot", "config.json")
	}
	path := flag.String("config", defaultConfig, "configuration JSON path")
	check := flag.Bool("check", false, "validate configuration and cake executable without network or model calls")
	checkBot := flag.Bool("check-bot", false, "print bot username and topic capability from getMe; does not poll, send, or run cake")
	showConfig := flag.Bool("show-config", false, "print the resolved non-secret configuration; does not read the token or run cake")
	version := flag.Bool("version", false, "print build version and VCS revision; does not load configuration")
	tokenFile := flag.String("token-file", "", "read bot token from a private file instead of environment")
	discover := flag.Bool("discover-owner", false, "show sender IDs from private messages to your bot; does not run cake")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected arguments; use -help")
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
	if *showConfig {
		cfg, err := config.Load(*path)
		if err != nil {
			return err
		}
		printConfig(os.Stdout, *path, cfg)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if *tokenFile != "" && !*check {
		f, err := os.Open(*tokenFile)
		if err != nil {
			return errors.New("cannot open bot token file")
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			f.Close()
			return errors.New("bot token file must be a regular file with mode 0600 or stricter")
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		if err != nil || len(data) > 4096 {
			return errors.New("cannot read bot token file or token file too large")
		}
		token = strings.TrimSpace(string(data))
	}
	if *checkBot {
		if token == "" {
			return errors.New("set TELEGRAM_BOT_TOKEN or use -token-file")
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
			return errors.New("set TELEGRAM_BOT_TOKEN or use -token-file locally first")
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
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	binary, err := exec.LookPath(cfg.CakeBinary)
	if err != nil {
		return fmt.Errorf("cake executable: %w", err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return err
	}
	cfg.CakeBinary = binary
	compactor := "disabled"
	if cfg.Compaction.Enabled {
		path, err := exec.LookPath(cfg.Compaction.Binary)
		if err != nil {
			return fmt.Errorf("cake-compact executable: %w", err)
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return err
		}
		cfg.Compaction.Binary = path
		compactor = path
	}
	if *check {
		fmt.Printf("Configuration valid: %d projects, default %s, cake %s, compactor %s\n", len(cfg.Projects), cfg.DefaultProject, binary, compactor)
		return nil
	}
	if token == "" {
		return errors.New("set TELEGRAM_BOT_TOKEN or use -token-file")
	}
	store, err := state.Open(cfg.StatePath)
	if err != nil {
		return err
	}
	defer store.Close()
	service := bridge.Bridge{Config: cfg, Store: store, Telegram: telegram.New(token), Runner: runner.Runner{Binary: binary}, Compactor: compact.Client{}}
	log.Printf("cake-bot ready; project %s", cfg.DefaultProject)
	return service.Run(ctx)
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
	fmt.Fprintf(w, "state_path: %s\n", cfg.StatePath)
	fmt.Fprintf(w, "lanes:\n  max_concurrent: %d\n  max_pending_per_project: %d\n  coalesce: %t\n", cfg.Lanes.MaxConcurrent, cfg.Lanes.MaxPendingPerProject, cfg.Lanes.Coalesce)
	fmt.Fprintf(w, "routing:\n  topics: %s\n  reply: %t\n  prefix: %t\n", cfg.Routing.Topics, cfg.Routing.Reply, cfg.Routing.Prefix)
	fmt.Fprintf(w, "compaction:\n  enabled: %t\n  binary: %s\n  threshold_percent: %d\n  keep_tokens: %d\n", cfg.Compaction.Enabled, cfg.Compaction.Binary, cfg.Compaction.ThresholdPercent, cfg.Compaction.KeepTokens)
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

type buildVersion struct {
	Version  string
	Revision string
	Modified string
}

func currentBuildVersion() buildVersion {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return buildVersion{Version: "unknown", Revision: "unknown", Modified: "unknown"}
	}
	return buildVersionFrom(info)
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
