package config

import (
	"testing"

	"devshard/cmd/gateway/env"
)

// Test flow:
//  1. Build a config with GATEWAY_CHAT_FRAMES unset, then with it set false.
//  2. Assert unset keeps the default on, and a set false turns signing off.
func TestBuildAppliesTheChatFramesSwitch(t *testing.T) {
	enabled, err := Build(env.Values{}, Overrides{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !enabled.Server.ChatFramesEnabled {
		t.Fatal("ChatFramesEnabled = false, want the default on")
	}

	off := false
	disabled, err := Build(env.Values{ChatFramesEnabled: &off}, Overrides{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if disabled.Server.ChatFramesEnabled {
		t.Fatal("ChatFramesEnabled = true, want the environment's false")
	}
}
