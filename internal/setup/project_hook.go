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

// HookFileVersion is the only hooks.json version cake loads. Project add writes
// it when absent; doctor rejects anything else before a turn fails.
const HookFileVersion = 1

// hookEventSources mirrors cake's HookEvent::has_source table. It also acts as
// the supported-event allowlist so project add and doctor reject a file that
// cake's loader would reject.
var hookEventSources = map[string]bool{
	"SessionStart":       true,
	"UserPromptSubmit":   false,
	"PreToolUse":         true,
	"PostToolUse":        true,
	"PostToolUseFailure": true,
	"Stop":               false,
	"ErrorOccurred":      false,
	"SessionEnd":         false,
}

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
		State         string       `json:"state"`
		InvalidReason string       `json:"invalid_reason"`
		Authority     []trustEntry `json:"authority"`
		Changes       []trustEntry `json:"changes"`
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
	paths := make([]string, 0, len(report.Data.Authority)+len(report.Data.Changes)+1)
	if reason := strings.TrimSpace(report.Data.InvalidReason); reason != "" {
		paths = append(paths, "invalid: "+reason)
	}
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
	localPath := filepath.Join(projectRoot, ".cake", "hooks.local.json")
	localRegistered, _, _, err := InspectHookFile(localPath)
	if err != nil {
		return fmt.Errorf("%s: %w", localPath, err)
	}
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
	var hookConfig []byte
	hooksChanged := false
	if localRegistered {
		// Do not add a second registration when the personal hooks file already
		// provides one; cake loads both files additively.
		if _, _, _, err := InspectHookFile(hooksPath); err != nil {
			return fmt.Errorf("%s: %w", hooksPath, err)
		}
	} else {
		hookConfig, hooksChanged, err = prepareHookConfig(hooksPath)
		if err != nil {
			return err
		}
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
	case localRegistered:
		fmt.Fprintf(m.out(), "Hook already registered in %s\n", localPath)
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

type hookFileSnapshot struct {
	path   string
	exists bool
	data   []byte
	mode   os.FileMode
}

// hookFilesSnapshot records the hook files and directories before project add
// changes them, so a later configuration or trust failure can be rolled back.
type hookFilesSnapshot struct {
	files          []hookFileSnapshot
	cakeDir        string
	hookDir        string
	cakeDirExisted bool
	hookDirExisted bool
}

func snapshotHookFiles(projectRoot string) (*hookFilesSnapshot, error) {
	cakeDir := filepath.Join(projectRoot, ".cake")
	hookDir := filepath.Join(cakeDir, "hooks")
	snapshot := &hookFilesSnapshot{cakeDir: cakeDir, hookDir: hookDir}
	var err error
	snapshot.cakeDirExisted, err = dirExists(cakeDir)
	if err != nil {
		return nil, err
	}
	snapshot.hookDirExisted, err = dirExists(hookDir)
	if err != nil {
		return nil, err
	}
	for _, path := range []string{
		filepath.Join(hookDir, "interaction_context.py"),
		filepath.Join(hookDir, "telegram.md"),
		filepath.Join(cakeDir, "hooks.json"),
	} {
		file := hookFileSnapshot{path: path}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			snapshot.files = append(snapshot.files, file)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", path)
		}
		file.exists = true
		file.mode = info.Mode().Perm()
		file.data, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		snapshot.files = append(snapshot.files, file)
	}
	return snapshot, nil
}

func restoreHookFiles(snapshot *hookFilesSnapshot) error {
	if snapshot == nil {
		return nil
	}
	var firstErr error
	for _, file := range snapshot.files {
		var err error
		if file.exists {
			err = writeFileAtomic(file.path, file.data, file.mode)
		} else {
			err = removeIfExists(file.path)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if !snapshot.hookDirExisted {
		_ = os.Remove(snapshot.hookDir)
	}
	if !snapshot.cakeDirExisted {
		_ = os.Remove(snapshot.cakeDir)
	}
	return firstErr
}

func dirExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s is not a directory", path)
	}
	return true, nil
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
	_, hasVersion, err := parseHookVersion(top)
	if err != nil {
		return nil, false, err
	}
	if err := validateHookShape(top); err != nil {
		return nil, false, err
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
				if hasVersion {
					return contents, false, nil
				}
				top["version"] = json.RawMessage("1")
				data, err := json.MarshalIndent(top, "", "  ")
				if err != nil {
					return nil, false, err
				}
				return append(data, '\n'), true, nil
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
	if !hasVersion {
		top["version"] = json.RawMessage("1")
	}
	data, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(data, '\n'), true, nil
}

// ValidateHookFile parses a hooks file, requires the one version cake
// supports, and validates the hook entry shape. Doctor uses it before
// reporting a project hook as healthy.
func ValidateHookFile(contents []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(contents, &top); err != nil {
		return fmt.Errorf("parse hooks.json: %w", err)
	}
	if top == nil {
		return errors.New("hooks.json must contain a JSON object")
	}
	_, present, err := parseHookVersion(top)
	if err != nil {
		return err
	}
	if !present {
		return errors.New("hooks.json is missing version 1")
	}
	if _, ok := top["hooks"]; !ok {
		return errors.New("hooks.json is missing hooks")
	}
	return validateHookShape(top)
}

// InspectHookFile validates a hooks file and reports whether it registers the
// interaction hook. failClosed reports the setting on the first matching
// command; exists distinguishes a missing file from a malformed one.
func InspectHookFile(path string) (registered, failClosed, exists bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	if !info.Mode().IsRegular() {
		return false, false, true, fmt.Errorf("%s is not a regular file", path)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return false, false, true, err
	}
	if err := ValidateHookFile(contents); err != nil {
		return false, false, true, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(contents, &top); err != nil {
		return false, false, true, fmt.Errorf("parse hooks.json: %w", err)
	}
	var hooks map[string]json.RawMessage
	if raw, ok := top["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return false, false, true, fmt.Errorf("hooks.json hooks must be an object: %w", err)
		}
		if hooks == nil {
			return false, false, true, errors.New("hooks.json hooks must be an object")
		}
	}
	raw, ok := hooks["UserPromptSubmit"]
	if !ok {
		return false, false, true, nil
	}
	var groups []json.RawMessage
	if err := json.Unmarshal(raw, &groups); err != nil {
		return false, false, true, fmt.Errorf("hooks.json UserPromptSubmit must be an array: %w", err)
	}
	if groups == nil {
		return false, false, true, errors.New("hooks.json UserPromptSubmit must be an array")
	}
	for _, group := range groups {
		var parsed struct {
			Hooks []struct {
				Command    string `json:"command"`
				FailClosed bool   `json:"fail_closed"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(group, &parsed); err != nil {
			return false, false, true, fmt.Errorf("parse UserPromptSubmit group: %w", err)
		}
		for _, hook := range parsed.Hooks {
			if strings.Contains(hook.Command, "interaction_context.py") {
				return true, hook.FailClosed, true, nil
			}
		}
	}
	return false, false, true, nil
}

func validateHookShape(top map[string]json.RawMessage) error {
	raw, ok := top["hooks"]
	if !ok {
		return nil
	}
	var hooks map[string]json.RawMessage
	if err := json.Unmarshal(raw, &hooks); err != nil {
		return fmt.Errorf("hooks.json hooks must be an object: %w", err)
	}
	if hooks == nil {
		return errors.New("hooks.json hooks must be an object")
	}
	for event, rawGroups := range hooks {
		hasSource, supported := hookEventSources[event]
		if !supported {
			return fmt.Errorf("hooks.json %s is not a supported hook event", event)
		}
		var groups []json.RawMessage
		if err := json.Unmarshal(rawGroups, &groups); err != nil {
			return fmt.Errorf("hooks.json %s must be an array: %w", event, err)
		}
		if groups == nil {
			return fmt.Errorf("hooks.json %s must be an array", event)
		}
		for _, group := range groups {
			var parsed struct {
				Matcher *string `json:"matcher"`
				Hooks   []struct {
					Type          string  `json:"type"`
					Command       string  `json:"command"`
					Timeout       *int    `json:"timeout"`
					FailClosed    *bool   `json:"fail_closed"`
					StatusMessage *string `json:"status_message"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(group, &parsed); err != nil {
				return fmt.Errorf("hooks.json %s group: %w", event, err)
			}
			if parsed.Matcher != nil && !hasSource {
				return fmt.Errorf("hooks.json %s does not support a matcher", event)
			}
			if parsed.Hooks == nil {
				return fmt.Errorf("hooks.json %s group must contain a hooks array", event)
			}
			for _, hook := range parsed.Hooks {
				if hook.Type != "command" {
					return fmt.Errorf("hooks.json %s hook type must be command, got %q", event, hook.Type)
				}
				if strings.TrimSpace(hook.Command) == "" {
					return fmt.Errorf("hooks.json %s hook command is empty", event)
				}
				if hook.Timeout != nil && *hook.Timeout < 0 {
					return fmt.Errorf("hooks.json %s hook timeout must not be negative", event)
				}
			}
		}
	}
	return nil
}

func parseHookVersion(top map[string]json.RawMessage) (version int, present bool, err error) {
	raw, ok := top["version"]
	if !ok {
		return 0, false, nil
	}
	if err := json.Unmarshal(raw, &version); err != nil {
		return 0, true, fmt.Errorf("hooks.json version must be an integer: %w", err)
	}
	if version != HookFileVersion {
		return version, true, fmt.Errorf("unsupported hooks.json version %d; expected %d", version, HookFileVersion)
	}
	return version, true, nil
}
