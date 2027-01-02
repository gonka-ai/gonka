package mockdapi

import (
	"fmt"
	"strings"
	"time"

	"devshard/chainoracle/params"
	cosrv "devshard/chainoracle/server"
	"devshard/testenv/gatewayphase"
)

type Config struct {
	GRPCAddr           string
	HTTPAddr           string
	ChainGRPCAddr      string
	ChainRPCAddr       string
	ChainTestenvURL    string
	MLEndpoint         string
	MLNodes            []params.MLNode
	ChainPollInterval  time.Duration
	BlockInterval      time.Duration
	ChainID            string
	Versions           []cosrv.Version
	BinaryDir          string
	BlockSeed          int64
	GatewayBlockHeight int64
	GatewayEpochIndex  uint64
	OmitBlockRoutes    bool
	MLNodeHosts        map[string]string
	HostAddrs          map[string]string
	PhaseSchedule      []gatewayphase.Step
}

type MLNode = params.MLNode

func DefaultConfig() Config {
	return Config{
		GRPCAddr:          ":9400",
		HTTPAddr:          ":9100",
		ChainGRPCAddr:     "127.0.0.1:9090",
		ChainRPCAddr:      "http://127.0.0.1:26657",
		MLEndpoint:        "http://mock-openai-0:8088",
		ChainPollInterval: time.Second,
		BlockInterval:     time.Second,
		ChainID:           "gonka-test",
		BlockSeed:         42,
		Versions: []cosrv.Version{
			{Name: "v2", Binary: "file:///opt/devshard/devshardd", SHA256: "0000000000000000000000000000000000000000000000000000000000000000"},
		},
	}
}

func ParsePairsEnv(raw string) (map[string]string, error) {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" || value == "" {
			return nil, fmt.Errorf("invalid entry %q (want key=value)", part)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		out[key] = value
	}
	return out, nil
}
