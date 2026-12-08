package loadtest

import (
	"context"
	"encoding/json"
	"fmt"
	"gopkg.in/yaml.v3"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// validate keeps legacy settings from silently disappearing on the new engine.
func (g Gateway) validate() error {
	switch g.Implementation {
	case "", "devshardctl":
		if g.Image != "" || g.Protocol != "" || g.EngineLoserGrace != "" {
			return fmt.Errorf("gateway image, protocol and engine_loser_grace require implementation: gateway")
		}
	case "gateway":
		if g.Image == "" || g.Protocol == "" {
			return fmt.Errorf("standalone gateway requires image and protocol")
		}
		if g.Redundancy.SecondaryWaitAfterWinner != "" {
			return fmt.Errorf("standalone gateway uses engine_loser_grace, not legacy redundancy")
		}
		for _, value := range g.ParticipantThrottle.settings() {
			if value != "" {
				return fmt.Errorf("standalone gateway does not support legacy participant_throttle settings")
			}
		}
		if g.EscrowRotation.Enabled {
			return fmt.Errorf("standalone gateway rotation scenarios are not supported yet")
		}
		if g.EngineLoserGrace != "" {
			grace, err := time.ParseDuration(g.EngineLoserGrace)
			if err != nil || grace < 30*time.Second || grace > 24*time.Hour {
				return fmt.Errorf("gateway.engine_loser_grace must be between 30s and 24h (at least the default inter-chunk stall)")
			}
		}
	default:
		return fmt.Errorf("gateway.implementation must be devshardctl or gateway")
	}
	return nil
}

func recordGatewayImage(ctx context.Context, gateway Gateway, outputDir string) error {
	body, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", `{"id":{{json .Id}},"architecture":{{json .Architecture}},"entrypoint":{{json .Config.Entrypoint}}}`, gateway.Image).Output()
	if err != nil {
		return fmt.Errorf("standalone gateway image %s is not available locally: %w", gateway.Image, err)
	}
	var record map[string]any
	if err := json.Unmarshal(body, &record); err != nil {
		return err
	}
	record["image"] = gateway.Image
	record["protocol"] = gateway.Protocol
	record["implementation"] = "gateway"
	body, err = json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outputDir, "gateway-image.json"), append(body, '\n'), 0o644)
}

// Precedence is CLI > build manifest > scenario. Copy the manifest so a run
// never mutates a caller's reusable build definition.
func resolveGatewayImage(s Scenario, build *Build, image string) (Scenario, *Build, error) {
	if s.Gateway.Implementation != "gateway" {
		if image != "" {
			return s, build, fmt.Errorf("-gateway-image requires gateway.implementation: gateway; use -build for the legacy gateway")
		}
		return s, build, nil
	}
	if build != nil {
		copied := *build
		build = &copied
		s.Gateway.Image = build.Images.Gateway
	}
	if image != "" {
		s.Gateway.Image = image
	}
	if build != nil {
		build.Images.Gateway = s.Gateway.Image
	}
	return s, build, s.Gateway.validate()
}

// Keep the source YAML and its comments, but record the effective image so
// saved-run reports and rechecks describe what actually ran.
func saveRunScenario(source, destination string, effective Scenario) error {
	body, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if effective.Gateway.Implementation == "gateway" {
		var document yaml.Node
		if err := yaml.Unmarshal(body, &document); err != nil {
			return err
		}
		root := document.Content[0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value != "gateway" {
				continue
			}
			gateway := root.Content[i+1]
			found := false
			for j := 0; j+1 < len(gateway.Content); j += 2 {
				if gateway.Content[j].Value == "image" {
					gateway.Content[j+1].Value = effective.Gateway.Image
					found = true
					break
				}
			}
			if !found {
				gateway.Content = append(gateway.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "image"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: effective.Gateway.Image})
			}
		}
		body, err = yaml.Marshal(&document)
		if err != nil {
			return err
		}
	}
	return os.WriteFile(destination, body, 0o644)
}
