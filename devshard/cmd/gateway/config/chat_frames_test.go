package config

import (
	"errors"
	"testing"

	"devshard/cmd/gateway/env"
)

// Test flow:
//  1. Build a config with GATEWAY_CHAT_FRAMES_ENABLED unset, then with it set false.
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
	if disabled.Server.ChatFramesSamplePercent != 100 {
		t.Fatalf("ChatFramesSamplePercent = %d, want 100 when the proportion is unset", disabled.Server.ChatFramesSamplePercent)
	}

	sample := int64(10)
	sampled, err := Build(env.Values{ChatFramesSamplePercent: &sample}, Overrides{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if sampled.Server.ChatFramesSamplePercent != 10 {
		t.Fatalf("ChatFramesSamplePercent = %d, want 10", sampled.Server.ChatFramesSamplePercent)
	}
}

// Test flow:
//  1. Build with the environment switch off and a 10 percent sample, and admin overrides that turn the switch on and the sample to 0.
//  2. Assert the admin values win.
//  3. Build with a sample outside 0–100 and assert the build is refused.
//  4. Merge a null for the switch over a stored false and assert the field clears, and that a model block naming the switch is refused.
func TestBuildLetsAdminOverrideTheChatFramesSwitch(t *testing.T) {
	off := false
	on := true
	sample := int64(10)
	none := int64(0)
	built, err := Build(env.Values{ChatFramesEnabled: &off, ChatFramesSamplePercent: &sample}, Overrides{
		ChatFramesEnabled:       &on,
		ChatFramesSamplePercent: &none,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !built.Server.ChatFramesEnabled || built.Server.ChatFramesSamplePercent != 0 {
		t.Fatalf("enabled %v sample %d, want admin on and 0", built.Server.ChatFramesEnabled, built.Server.ChatFramesSamplePercent)
	}

	bad := int64(101)
	if _, err := Build(env.Values{}, Overrides{ChatFramesSamplePercent: &bad}); err == nil || !errors.Is(err, ErrInvalid) {
		t.Fatalf("Build(sample 101) = %v, want ErrInvalid", err)
	}

	stored := Overrides{ChatFramesEnabled: &off}
	cleared, err := stored.Merged([]byte(`{"chat_frames_enabled":null}`))
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if cleared.ChatFramesEnabled != nil {
		t.Fatalf("ChatFramesEnabled = %v, want cleared", *cleared.ChatFramesEnabled)
	}
	if _, err := (Overrides{}).Merged([]byte(`{"models":{"model-a":{"chat_frames_enabled":false}}}`)); err == nil {
		t.Fatal("Merged accepted chat_frames_enabled under a model")
	}
}
