package harness

import (
	"os"
	"strings"
)

type ObsProfile string

const (
	ObsProfileTempoAlloy     ObsProfile = "tempo-alloy"
	ObsProfileTempoPromtail  ObsProfile = "tempo-promtail"
	ObsProfileJaegerAlloy    ObsProfile = "jaeger-alloy"
	ObsProfileJaegerPromtail ObsProfile = "jaeger-promtail"
	DefaultObsProfile                   = ObsProfileTempoAlloy
	envObsProfile                       = "TESTENV_OBS_PROFILE"
)

func ResolveObsProfile() ObsProfile {
	raw := strings.TrimSpace(os.Getenv(envObsProfile))
	if raw == "" {
		return DefaultObsProfile
	}
	p := ObsProfile(raw)
	switch p {
	case ObsProfileTempoAlloy, ObsProfileTempoPromtail, ObsProfileJaegerAlloy, ObsProfileJaegerPromtail:
		return p
	default:
		return DefaultObsProfile
	}
}

func (p ObsProfile) OTELEndpoint() string {
	switch p {
	case ObsProfileTempoAlloy, ObsProfileJaegerAlloy:
		return "http://alloy:4317"
	case ObsProfileTempoPromtail:
		return "http://tempo:4317"
	case ObsProfileJaegerPromtail:
		return "http://jaeger:4317"
	default:
		return ObsProfileTempoAlloy.OTELEndpoint()
	}
}

func (p ObsProfile) TraceBackend() string {
	switch p {
	case ObsProfileJaegerAlloy, ObsProfileJaegerPromtail:
		return "jaeger"
	default:
		return "tempo"
	}
}

func (p ObsProfile) UsesAlloy() bool {
	return p == ObsProfileTempoAlloy || p == ObsProfileJaegerAlloy
}

func (p ObsProfile) UsesPromtail() bool {
	return p == ObsProfileTempoPromtail || p == ObsProfileJaegerPromtail
}

func (p ObsProfile) LokiTraceDatasourceUID() string {
	return p.TraceBackend()
}

func (p ObsProfile) AlloyTraceConfigFile() string {
	switch p.TraceBackend() {
	case "jaeger":
		return "config.jaeger.trace.alloy"
	default:
		return "config.tempo.trace.alloy"
	}
}

func (p ObsProfile) ComposeFragmentNames() []string {
	var out []string
	switch p.TraceBackend() {
	case "tempo":
		out = append(out, "docker-compose.observability.tempo.yml")
	default:
		out = append(out, "docker-compose.observability.jaeger.yml")
	}
	if p.UsesAlloy() {
		out = append(out, "docker-compose.observability.alloy.yml")
	}
	if p.UsesPromtail() {
		out = append(out, "docker-compose.observability.promtail.yml")
	}
	return out
}

func (p ObsProfile) IPServices() []string {
	services := []string{"prometheus", "loki", "grafana"}
	switch p.TraceBackend() {
	case "tempo":
		services = append(services, "tempo")
	default:
		services = append(services, "jaeger")
	}
	if p.UsesAlloy() {
		services = append(services, "alloy")
	}
	if p.UsesPromtail() {
		services = append(services, "promtail")
	}
	return services
}

type hostPublishedPort struct {
	service string
	port    int
}

func (p ObsProfile) hostPublishedPorts() []hostPublishedPort {
	ports := []hostPublishedPort{
		{service: "loki", port: 3100},
		{service: "prometheus", port: 9090},
		{service: "grafana", port: 3000},
	}
	if p.TraceBackend() == "tempo" {
		ports = append(ports, hostPublishedPort{service: "tempo", port: 3200})
	} else {
		ports = append(ports, hostPublishedPort{service: "jaeger", port: 16686})
	}
	if p.UsesAlloy() {
		ports = append(ports, hostPublishedPort{service: "alloy", port: 12345})
	}
	return ports
}
