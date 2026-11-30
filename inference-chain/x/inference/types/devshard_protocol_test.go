package types

import "testing"

func TestDevshardUsesInferenceAccounting(t *testing.T) {
	for _, version := range []string{"v0.2.18", "v1", "v4.1r5", "v6", "6.9.1", "V6r2", " v6 ", "v0006"} {
		t.Run("legacy/"+version, func(t *testing.T) {
			if DevshardUsesInferenceAccounting(version) {
				t.Fatalf("%q must retain legacy accounting", version)
			}
		})
	}
	for _, version := range []string{"v7", "v7.0.1", "v7r2", "V7.1", "7", "v8", "12.0.1", " v8 ", "dev", "testapp", "mainnet-canary", "v", "", "999999999999999999999"} {
		t.Run("current/"+version, func(t *testing.T) {
			if !DevshardUsesInferenceAccounting(version) {
				t.Fatalf("%q must use inference accounting", version)
			}
		})
	}
}
