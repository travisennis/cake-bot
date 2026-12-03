package compact

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeFakeCompactor writes an executable shell script standing in for
// cake-compact and returns its path.
func writeFakeCompactor(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-cake-compact")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestArgsAlwaysThresholdsAndNeverSelectsASummarizer(t *testing.T) {
	args := Options{
		SessionID:        "11111111-2222-3333-4444-555555555555",
		CakeBin:          "/usr/local/bin/cake",
		ThresholdPercent: 80,
		KeepTokens:       20000,
	}.Args()
	want := []string{
		"compact", "-json", "-threshold",
		"-threshold-percent", "80",
		"-keep-tokens", "20000",
		"-cake-bin", "/usr/local/bin/cake",
		"--", "11111111-2222-3333-4444-555555555555",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("Args() = %v, want %v", args, want)
	}
	for _, arg := range args {
		if strings.Contains(arg, "summarizer") || arg == "-model" || arg == "-profile" || arg == "-reasoning-effort" {
			t.Fatalf("bridge must not select a summarizer: %v", args)
		}
	}

	// Zero values are omitted so the compactor applies its own defaults.
	args = Options{SessionID: "s-1"}.Args()
	want = []string{"compact", "-json", "-threshold", "--", "s-1"}
	if !slices.Equal(args, want) {
		t.Fatalf("minimal Args() = %v, want %v", args, want)
	}
}

func TestCompactDecodesDocumentAndSanitizesEnvironment(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "env")
	t.Setenv("ENV_FILE", envPath)
	t.Setenv("TELEGRAM_BOT_TOKEN", "secret-token")
	t.Setenv("CAKE_INTERACTION_CHANNEL", "telegram")
	t.Setenv("CAKE_DATA_DIR", "/tmp/cake-data")
	argsPath := filepath.Join(t.TempDir(), "args")
	bin := writeFakeCompactor(t, `
printf '%s\n' "$@" >> "$ARGS_FILE"
printf 'token=%s\nchannel=%s\ndata=%s\n' "${TELEGRAM_BOT_TOKEN-unset}" "${CAKE_INTERACTION_CHANNEL-unset}" "${CAKE_DATA_DIR-unset}" > "$ENV_FILE"
cat <<'JSON'
{"compacted":true,"source_session_id":"s-1","session_id":"s-1","session_file":"/tmp/s-1.jsonl","in_place":true,"checkpoint_id":"c-1","boundary":7,"before_tokens":170000,"after_tokens":24000,"window":200000,"retained_count":4,"reason":""}
JSON
`)
	t.Setenv("ARGS_FILE", argsPath)
	res := Run(context.Background(), Options{
		Bin:              bin,
		SessionID:        "s-1",
		CakeBin:          "cake",
		ThresholdPercent: 80,
		KeepTokens:       20000,
	})
	if res.ExitCode != 0 || res.Err != nil || res.Canceled {
		t.Fatalf("result = %+v", res)
	}
	doc := res.Document
	if doc == nil {
		t.Fatal("no document decoded")
	}
	if !doc.Compacted || !doc.InPlace || doc.SessionID != "s-1" || doc.CheckpointID != "c-1" {
		t.Errorf("document identity = %+v", doc)
	}
	if doc.BeforeTokens != 170000 || doc.AfterTokens != 24000 || doc.Window != 200000 || doc.RetainedCount != 4 {
		t.Errorf("document numbers = %+v", doc)
	}
	raw, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	want := []string{
		"compact", "-json", "-threshold", "-threshold-percent", "80",
		"-keep-tokens", "20000", "-cake-bin", "cake", "--", "s-1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("invoked args = %v, want %v", got, want)
	}
	env, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(env) != "token=unset\nchannel=unset\ndata=/tmp/cake-data\n" {
		t.Fatalf("compactor environment leaked bridge state: %q", env)
	}
}

func TestCompactUsesProvidedEnvironment(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "env")
	bin := writeFakeCompactor(t, `
printf 'custom=%s\ntoken=%s\nchannel=%s\n' "${CUSTOM_ENV-unset}" "${TELEGRAM_BOT_TOKEN-unset}" "${CAKE_INTERACTION_CHANNEL-unset}" > "$ENV_FILE"
cat <<'JSON'
{"compacted":false,"reason":"below threshold"}
JSON
`)
	res := Run(context.Background(), Options{
		Bin:       bin,
		SessionID: "s-1",
		Env: []string{
			"ENV_FILE=" + envPath,
			"CUSTOM_ENV=from-env",
			"TELEGRAM_BOT_TOKEN=secret",
			"CAKE_INTERACTION_CHANNEL=telegram",
		},
	})
	if res.ExitCode != 0 || res.Err != nil || res.Document == nil {
		t.Fatalf("result = %+v", res)
	}
	body, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "custom=from-env\ntoken=unset\nchannel=unset\n" {
		t.Fatalf("compactor environment = %q", body)
	}
}

func TestCompactNoOpDocument(t *testing.T) {
	bin := writeFakeCompactor(t, `
cat <<'JSON'
{"compacted":false,"reason":"below threshold: 1000 < 160000 estimated input tokens","source_session_id":"s-1","before_tokens":1000}
JSON
`)
	res := Run(context.Background(), Options{Bin: bin, SessionID: "s-1", ThresholdPercent: 80})
	if res.ExitCode != 0 || res.Err != nil || res.Document == nil {
		t.Fatalf("result = %+v", res)
	}
	if res.Document.Compacted || !strings.Contains(res.Document.Reason, "below threshold") {
		t.Fatalf("document = %+v, want a no-op with a reason", res.Document)
	}
}

func TestCompactFailureReportsBoundedStderr(t *testing.T) {
	bin := writeFakeCompactor(t, `echo "cake sessions checkpoint is unavailable; upgrade cake" >&2; exit 1`)
	res := Run(context.Background(), Options{Bin: bin, SessionID: "s-1"})
	if res.ExitCode != 1 {
		t.Fatalf("exit = %d, want 1", res.ExitCode)
	}
	if res.Document != nil || res.Err != nil || res.Canceled {
		t.Fatalf("result = %+v, want a plain nonzero exit", res)
	}
	if !strings.Contains(res.Stderr, "unavailable; upgrade cake") {
		t.Fatalf("stderr = %q", res.Stderr)
	}
}

func TestCompactMissingBinary(t *testing.T) {
	res := Run(context.Background(), Options{
		Bin:       filepath.Join(t.TempDir(), "does-not-exist"),
		SessionID: "s-1",
	})
	if res.Err == nil {
		t.Fatalf("result = %+v, want a start error", res)
	}
	if res.Document != nil || res.Canceled {
		t.Fatalf("result = %+v", res)
	}
}

func TestCompactMalformedOutput(t *testing.T) {
	bin := writeFakeCompactor(t, `echo 'not a document'`)
	res := Run(context.Background(), Options{Bin: bin, SessionID: "s-1"})
	if res.ExitCode != 0 || res.Err == nil {
		t.Fatalf("result = %+v, want a decode error", res)
	}
}

func TestCompactBoundsOutput(t *testing.T) {
	bin := writeFakeCompactor(t, `head -c 1100000 /dev/zero | tr '\0' x; exit 0`)
	res := Run(context.Background(), Options{Bin: bin, SessionID: "s-1"})
	if res.Err == nil {
		t.Fatalf("result = %+v, want an output-size error", res)
	}
	if !strings.Contains(res.Err.Error(), "exceeded") {
		t.Fatalf("error = %v", res.Err)
	}
}

func TestCompactCancellationReapsProcessGroup(t *testing.T) {
	bin := writeFakeCompactor(t, `exec sleep 30`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res := Run(ctx, Options{Bin: bin, SessionID: "s-1", waitDelay: 500 * time.Millisecond})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancellation took %s", elapsed)
	}
	if !res.Canceled {
		t.Fatalf("result = %+v, want canceled", res)
	}
	if res.Document != nil {
		t.Fatalf("canceled run produced a document: %+v", res.Document)
	}
}

func TestCompactRequiresSession(t *testing.T) {
	res := Run(context.Background(), Options{Bin: "cake-compact"})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "session") {
		t.Fatalf("result = %+v, want a missing-session error", res)
	}
}
