package devshard

import (
	"fmt"
	"strings"

	"devshard/types"
)

func VersionedRoutePrefix(version string) string {
	return "/devshard/" + version
}

func DefaultRoutePrefix() string {
	return VersionedRoutePrefix(types.EffectiveStateRootAndProtocolVersion)
}

func ResolveVersionedRoutePrefix(version, routePrefix string) string {
	if routePrefix != "" {
		return routePrefix
	}
	return VersionedRoutePrefix(version)
}

func NormalizeRoutePrefix(routePrefix string) string {
	if strings.TrimSpace(routePrefix) == "" {
		return DefaultRoutePrefix()
	}
	normalized, _, err := ResolveRoutePrefix(routePrefix)
	if err != nil {
		return routePrefix
	}
	return normalized
}

// See docs/engine-contract.md, "Routes".
func ResolveRoutePrefix(routePrefix string) (string, string, error) {
	normalized := strings.TrimRight(strings.TrimSpace(routePrefix), "/")
	if !strings.HasPrefix(normalized, "/") {
		return "", "", fmt.Errorf("unsupported devshard route prefix %q", routePrefix)
	}
	parts := strings.Split(strings.TrimPrefix(normalized, "/"), "/")
	if len(parts) == 2 && parts[0] == "devshard" && parts[1] != "" {
		return normalized, parts[1], nil
	}

	return "", "", fmt.Errorf("unsupported devshard route prefix %q", routePrefix)
}

func VersionForRoutePrefix(routePrefix string) (string, error) {
	_, version, err := ResolveRoutePrefix(NormalizeRoutePrefix(routePrefix))
	if err != nil {
		return "", err
	}
	return version, nil
}

func SessionPayloadPath(routePrefix, escrowID string) string {
	normalized := strings.TrimPrefix(NormalizeRoutePrefix(routePrefix), "/")
	return fmt.Sprintf("%s/sessions/%s/payloads", normalized, escrowID)
}

func VersionedSessionPayloadPath(version, escrowID string) string {
	return SessionPayloadPath(VersionedRoutePrefix(version), escrowID)
}

func SessionRPCPath(routePrefix, escrowID, procedure string) string {
	prefix := strings.TrimRight(NormalizeRoutePrefix(routePrefix), "/")
	proc := strings.TrimPrefix(strings.TrimSpace(procedure), "/")
	return fmt.Sprintf("%s/sessions/%s/rpc/%s", prefix, escrowID, proc)
}

const VersionlessRoutePrefix = "/devshard"

func VersionlessSessionDiffsPath(escrowID string) string {
	return fmt.Sprintf("%s/sessions/%s/diffs", VersionlessRoutePrefix, escrowID)
}

func VersionlessSessionMempoolPath(escrowID string) string {
	return fmt.Sprintf("%s/sessions/%s/mempool", VersionlessRoutePrefix, escrowID)
}

func VersionlessSessionSignaturesPath(escrowID string) string {
	return fmt.Sprintf("%s/sessions/%s/signatures", VersionlessRoutePrefix, escrowID)
}

func VersionlessStatsShardsPath() string {
	return VersionlessRoutePrefix + "/stats/shards"
}

func VersionlessStatsShardDetailPath(escrowID string) string {
	return fmt.Sprintf("%s/stats/shards/%s", VersionlessRoutePrefix, escrowID)
}

func VersionlessMetricsPath() string {
	return VersionlessRoutePrefix + "/metrics"
}

func VersionlessHealthzPath() string {
	return VersionlessRoutePrefix + "/healthz"
}

func RouterCatalogHealthzPath(version string) string {
	version = strings.Trim(strings.TrimSpace(version), "/")
	if version == "" {
		return ""
	}
	return "/" + version + "/healthz"
}
