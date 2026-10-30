package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/travisennis/cake-telegram/internal/telegram"
)

func TestPrintBotInfoOnlyPrintsCapabilityFields(t *testing.T) {
	var out bytes.Buffer
	printBotInfo(&out, telegram.BotInfo{
		ID:                        12345,
		Username:                  "cake_bot",
		HasTopicsEnabled:          true,
		AllowsUsersToCreateTopics: false,
	})
	want := "username: cake_bot\nhas_topics_enabled: true\nallows_users_to_create_topics: false\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "12345") {
		t.Fatal("output includes bot id")
	}
}
