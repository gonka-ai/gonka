package loadtest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

var faultBurnReasons = map[string]bool{"participant_ejected_no_send": true, "participant_cut_off_no_send": true, "participant_absent_from_chain_no_send": true}

var budgetBurnReasons = map[string]bool{"participant_throttled_no_send": true, "participant_catching_up_no_send": true}

type gatewayBurn struct {
	At       time.Time `json:"at"`
	EscrowID string    `json:"escrow_id"`
	Nonce    string    `json:"nonce"`
	Host     string    `json:"host"`
	Reason   string    `json:"reason"`
}

func readGatewayBurns(path string) ([]gatewayBurn, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read gateway trace %s: %w", path, err)
	}
	defer file.Close()
	burns := []gatewayBurn{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, gatewayBurnMessage) {
			continue
		}
		burn, ok, err := parseGatewayBurn(line)
		if err != nil {
			return nil, fmt.Errorf("parse ghost line in %s: %w", path, err)
		}
		if ok {
			burns = append(burns, burn)
		}
	}
	return burns, scanner.Err()
}

func parseGatewayBurn(line string) (gatewayBurn, bool, error) {
	fields := logLineFields(line)
	if fields["msg"] != gatewayBurnMessage || fields["nonce"] == "" {
		return gatewayBurn{}, false, nil
	}
	if _, err := strconv.ParseUint(fields["nonce"], 10, 64); err != nil {
		return gatewayBurn{}, false, fmt.Errorf("nonce %q: %w", fields["nonce"], err)
	}
	burn := gatewayBurn{EscrowID: fields["escrow"], Nonce: fields["nonce"], Host: fields["host"], Reason: fields["reason"]}
	if at, err := time.Parse(time.RFC3339Nano, fields["time"]); err == nil {
		burn.At = at.UTC()
	}
	return burn, true, nil
}

func logLineFields(line string) map[string]string {
	fields := map[string]string{}
	if start := strings.Index(line, "{"); start >= 0 && json.Valid([]byte(line[start:])) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line[start:]), &record); err != nil {
			return fields
		}
		for key, value := range record {
			switch v := value.(type) {
			case string:
				fields[key] = v
			case float64:
				fields[key] = strconv.FormatFloat(v, 'f', -1, 64)
			}
		}
	} else {
		for _, field := range strings.Fields(line) {
			if key, value, ok := strings.Cut(field, "="); ok {
				fields[key] = strings.Trim(value, `"`)
			}
		}
	}
	return fields
}

type ghostSet map[string]map[string]bool

func newGhostSet(burns []gatewayBurn, excused func(gatewayBurn) bool) ghostSet {
	set := ghostSet{"": {}}
	for _, burn := range burns {
		left := excused != nil && excused(burn)
		if set[burn.EscrowID] == nil {
			set[burn.EscrowID] = map[string]bool{}
		}
		set[burn.EscrowID][burn.Nonce] = left
		set[""][burn.Nonce] = set[""][burn.Nonce] || left
	}
	return set
}

func (g ghostSet) escrow(id string) map[string]bool {
	return g[id]
}

// See devshard/docs/testenv.md#burns-stalls-and-attribution.
func burnExcuse(in InvariantInputs) func(gatewayBurn) bool {
	c := newInvariantContext(in)
	return func(burn gatewayBurn) bool {
		if burn.Host == "" {
			return false
		}
		for _, participant := range c.participants {
			if !strings.HasSuffix(participant, burn.Host) {
				continue
			}
			if faultBurnReasons[burn.Reason] && c.inForegroundWindow(participant, burn.At, burn.At) {
				return true
			}
			for _, w := range c.faultyDuring(participant, burn.At, burn.At) {
				if budgetBurnReasons[burn.Reason] && w.Event.Params["observe"] == "host_rate_limited" {
					return true
				}
			}
		}
		return false
	}
}

func burnedNonces(burns []gatewayBurn) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, burn := range burns {
		if out[burn.EscrowID] == nil {
			out[burn.EscrowID] = map[string]bool{}
		}
		out[burn.EscrowID][burn.Nonce] = true
	}
	return out
}
