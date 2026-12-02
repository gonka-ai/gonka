package env

import (
	"devshard/cmd/gateway/internal/logkey"
	"devshard/logging"
)

var removedVariables = []struct{ name, replacement string }{
	{"GATEWAY_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "GATEWAY_INPUT_TOKENS_PER_10000_WEIGHT and GATEWAY_OUTPUT_TOKENS_PER_10000_WEIGHT"},
	{"GATEWAY_POC_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "GATEWAY_POC_INPUT_TOKENS_PER_10000_WEIGHT and GATEWAY_POC_OUTPUT_TOKENS_PER_10000_WEIGHT"},
}

func warnRemovedVariables() {
	for _, removed := range removedVariables {
		if lookup(removed.name) != "" {
			logging.Warn("environment variable "+removed.name+" is no longer read: set "+removed.replacement+" instead, in tokens; the models it was set for run on the token defaults",
				logkey.Subsystem, "env", logkey.Recorded, removed.name)
		}
	}
}
