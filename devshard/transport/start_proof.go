package transport

import (
	json "github.com/goccy/go-json"

	"devshard/types"
)

type startProofBody struct {
	ProtocolVersion string     `json:"protocol_version"`
	Diffs           []DiffJSON `json:"diffs"`
}

func PeekStartProof(body []byte) (diffs []types.Diff, protocolVersion string, err error) {
	if len(body) == 0 {
		return nil, "", nil
	}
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
