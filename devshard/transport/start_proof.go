package transport

import (
	json "github.com/goccy/go-json"

	"devshard/types"
)

type startProofBody struct {
	ProtocolVersion string     `json:"protocol_version"`
	Diffs           []DiffJSON `json:"diffs"`
}

// PeekStartProof extracts creator-signed start diffs and an optional claimed
// protocol_version from a challenge / verify JSON body. Unknown shapes return
// empty diffs (caller treats that as no proof).
func PeekStartProof(body []byte) (diffs []types.Diff, protocolVersion string, err error) {
	if len(body) == 0 {
		return nil, "", nil
	}
	// Any group peer reaches this before a session exists, on every challenge
	// and verify route. PageLimits is the widest of their budgets; the route
	// applies its own once bound.
	if err := CheckDiffsJSONBody(body, PageLimits); err != nil {
		return nil, "", err
	}
	var wrap startProofBody
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, "", err
	}
	diffs, err = DiffsFromJSON(wrap.Diffs, PageLimits)
	if err != nil {
		return nil, "", err
	}
	return diffs, wrap.ProtocolVersion, nil
}
