package setup

import (
	"strings"
	"testing"
)

func TestValidateHookFileMatchesCakeShape(t *testing.T) {
	valid := `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py"}]}]}}`
	if err := ValidateHookFile([]byte(valid)); err != nil {
		t.Fatalf("valid hook file: %v", err)
	}

	for _, tc := range []struct {
		name     string
		contents string
		want     string
	}{
		{
			name:     "missing hooks",
			contents: `{"version":1}`,
			want:     "missing hooks",
		},
		{
			name:     "unknown event",
			contents: `{"version":1,"hooks":{"Bogus":[]}}`,
			want:     "not a supported hook event",
		},
		{
			name:     "matcher without source",
			contents: `{"version":1,"hooks":{"UserPromptSubmit":[{"matcher":"Bash","hooks":[{"type":"command","command":"true"}]}]}}`,
			want:     "does not support a matcher",
		},
		{
			name:     "non-command hook",
			contents: `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"prompt","command":"true"}]}]}}`,
			want:     "hook type must be command",
		},
		{
			name:     "empty command",
			contents: `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"  "}]}]}}`,
			want:     "command is empty",
		},
		{
			name:     "negative timeout",
			contents: `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"true","timeout":-1}]}]}}`,
			want:     "timeout must not be negative",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHookFile([]byte(tc.contents))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateHookFile() = %v, want %q", err, tc.want)
			}
		})
	}
}
