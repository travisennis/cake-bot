package setup

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed templates/interaction_context.py
var interactionContextPython []byte

//go:embed templates/telegram.md
var interactionTelegramMarkdown []byte

const interactionHookCommand = "python3 .cake/hooks/interaction_context.py"

const agentsException = `Add this exception to the project's AGENTS.md when it has desktop/browser handoffs:

## Interaction channel

When the current invocation's hook context identifies Telegram, the user is
remote. Follow that context instead of desktop/browser handoffs in this file
or routed guides: return URLs in chat, keep replies concise, and do not open
the host GUI. A generated local page is not automatically accessible remotely.
Preserve all existing verification, authorization, and data-handling rules.
Ordinary local CLI invocations retain the desktop workflows.`

type trustReport struct {
	Data struct {
		State     string       `json:"state"`
		Authority []trustEntry `json:"authority"`
		Changes   []trustEntry `json:"changes"`
	} `json:"data"`
}

type trustEntry struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Change string `json:"change"`
}

func (m ProjectManager) checkProjectTrust(projectRoot, cakePath string) (trustReport, error) {
	out, err := m.dirCommands().RunDir(projectRoot, cakePath, "trust", "--status", "--json")
	if err != nil {
		return trustReport{}, fmt.Errorf("check project trust: %w", err)
	}
	var report trustReport
	if err := json.Unmarshal(out, &report); err != nil {
		return trustReport{}, fmt.Errorf("parse cake trust status: %w", err)
	}
	if report.Data.State == "" {
		return trustReport{}, errors.New("cake trust status did not report a state")
	}
	return report, nil
}

func (m ProjectManager) trustProject(projectRoot, cakePath string) error {
	out, err := m.dirCommands().RunDir(projectRoot, cakePath, "trust")
	if err != nil {
		return fmt.Errorf("trust project: %w", err)
	}
	if text := strings.TrimSpace(string(out)); text != "" {
		fmt.Fprintln(m.out(), text)
	}
	return nil
}

func trustDetail(report trustReport) string {
	paths := make([]string, 0, len(report.Data.Authority)+len(report.Data.Changes))
	for _, entry := range report.Data.Authority {
		if entry.Path != "" {
			paths = append(paths, "authority "+entry.Path)
		}
	}
	for _, entry := range report.Data.Changes {
		if entry.Path != "" {
			path := "changed " + entry.Path
			if entry.Change != "" {
				path = entry.Change + " " + entry.Path
			}
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return "no authoritative .cake files reported"
	}
	return strings.Join(paths, ", ")
}

func (m ProjectManager) installInteractionHook(projectRoot string, dryRun bool) error {
	hookDir := filepath.Join(projectRoot, ".cake", "hooks")
	files := []struct {
		path string
		data []byte
	}{
		{filepath.Join(hookDir, "interaction_context.py"), interactionContextPython},
		{filepath.Join(hookDir, "telegram.md"), interactionTelegramMarkdown},
	}
	for _, file := range files {
		info, err := os.Lstat(file.path)
		if err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a regular file", file.path)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	hooksPath := filepath.Join(projectRoot, ".cake", "hooks.json")
	hookMode := os.FileMode(0644)
	if info, err := os.Lstat(hooksPath); err == nil && info.Mode().IsRegular() {
		hookMode = info.Mode().Perm()
	}
	hookConfig, hooksChanged, err := prepareHookConfig(hooksPath)
	if err != nil {
		return err
	}

	for _, file := range files {
		if _, err := os.Lstat(file.path); err == nil {
			fmt.Fprintf(m.out(), "Kept existing %s\n", file.path)
			continue
		}
		if dryRun {
			fmt.Fprintf(m.out(), "Would create %s\n", file.path)
			continue
		}
		if err := writeFileAtomic(file.path, file.data, 0644); err != nil {
			return err
		}
		fmt.Fprintf(m.out(), "Created %s\n", file.path)
	}

	switch {
	case !hooksChanged:
		fmt.Fprintf(m.out(), "Hook already registered in %s\n", hooksPath)
	case dryRun:
		fmt.Fprintf(m.out(), "Would register the UserPromptSubmit hook in %s\n", hooksPath)
	default:
		if err := writeFileAtomic(hooksPath, hookConfig, hookMode); err != nil {
			return err
		}
		fmt.Fprintf(m.out(), "Registered the UserPromptSubmit hook in %s\n", hooksPath)
	}
	fmt.Fprintln(m.out(), "\n"+agentsException)
	return nil
}

func prepareHookConfig(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return mergeHookRegistration([]byte("{}"))
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	return mergeHookRegistration(contents)
}

func mergeHookRegistration(contents []byte) ([]byte, bool, error) {
	if len(bytes.TrimSpace(contents)) == 0 {
		return nil, false, errors.New("hooks.json is empty; fix or remove it before adding the interaction hook")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(contents, &top); err != nil {
		return nil, false, fmt.Errorf("parse hooks.json: %w", err)
	}
	if top == nil {
		return nil, false, errors.New("hooks.json must contain a JSON object")
	}
	hooks := make(map[string]json.RawMessage)
	if raw, ok := top["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return nil, false, fmt.Errorf("hooks.json hooks must be an object: %w", err)
		}
		if hooks == nil {
			hooks = make(map[string]json.RawMessage)
		}
	}
	var groups []json.RawMessage
	if raw, ok := hooks["UserPromptSubmit"]; ok {
		if err := json.Unmarshal(raw, &groups); err != nil {
			return nil, false, fmt.Errorf("hooks.json UserPromptSubmit must be an array: %w", err)
		}
	}
	for _, group := range groups {
		var parsed struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(group, &parsed); err != nil {
			return nil, false, fmt.Errorf("parse UserPromptSubmit group: %w", err)
		}
		for _, hook := range parsed.Hooks {
			if strings.Contains(hook.Command, "interaction_context.py") {
				return contents, false, nil
			}
		}
	}
	entry := struct {
		Hooks []struct {
			Type       string `json:"type"`
			Command    string `json:"command"`
			Timeout    int    `json:"timeout"`
			FailClosed bool   `json:"fail_closed"`
		} `json:"hooks"`
	}{
		Hooks: []struct {
			Type       string `json:"type"`
			Command    string `json:"command"`
			Timeout    int    `json:"timeout"`
			FailClosed bool   `json:"fail_closed"`
		}{{
			Type:       "command",
			Command:    interactionHookCommand,
			Timeout:    5,
			FailClosed: true,
		}},
	}
	entryData, err := json.Marshal(entry)
	if err != nil {
		return nil, false, err
	}
	groups = append(groups, entryData)
	groupData, err := json.Marshal(groups)
	if err != nil {
		return nil, false, err
	}
	hooks["UserPromptSubmit"] = groupData
	hooksData, err := json.Marshal(hooks)
	if err != nil {
		return nil, false, err
	}
	top["hooks"] = hooksData
	if _, ok := top["version"]; !ok {
		top["version"] = json.RawMessage("1")
	}
	data, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(data, '\n'), true, nil
}
