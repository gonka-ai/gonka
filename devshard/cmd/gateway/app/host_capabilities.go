package app

import (
	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
)

func hostCapabilities(hosts *perf.Tracker, participants *limits.ParticipantLimiter, capacity *limits.Capacity) accounting.CapabilityFunc {
	return func(participant, model string) accounting.HostCapability {
		contextLimit, versionRefusals, toolRefusals, contextRefusals := hosts.Capability(participant, model)
		mediaRefusals := hosts.MediaRefusals(participant, model)
		capability := accounting.HostCapability{
			ProtocolVersionUnsupported: versionRefusals > 0,
			ToolChoiceUnsupported:      toolRefusals > 0,
			MediaUnsupported:           mediaRefusals > 0,
			ContextLimit:               contextLimit,
			VersionRefusals:            versionRefusals,
			ToolRefusals:               toolRefusals,
			ContextRefusals:            contextRefusals,
			MediaRefusals:              mediaRefusals,
			OutputOverruns:             hosts.OutputOverruns(participant, model),
		}
		if window, tracked := participants.WindowFor(participant, model); tracked {
			capability.InputWindowTokens = uint64(max(window.InputWindowTokens, 0))
			capability.OutputWindowTokens = uint64(max(window.OutputWindowTokens, 0))
			capability.InputWindowFloorTokens = uint64(max(window.InputFloorTokens, 0))
			capability.OutputWindowFloorTokens = uint64(max(window.OutputFloorTokens, 0))
			capability.InflightInputTokens = uint64(max(window.InflightInputTokens, 0))
			capability.InflightOutputTokens = uint64(max(window.InflightOutputTokens, 0))
			capability.PeakInflightInputTokens = uint64(max(window.PeakInputTokens, 0))
			capability.PeakInflightOutputTokens = uint64(max(window.PeakOutputTokens, 0))
			capability.WindowCutoff = string(window.Cutoff)
			capability.WindowWeight = uint64(max(capacity.ParticipantWeight(participant, model), 0))
		}
		return capability
	}
}
