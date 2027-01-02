package devshard

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
)

// See docs/engine-contract.md, "JSON".
func CanonicalizeJSON(data []byte) ([]byte, error) {
	return canonicalizePrompt(data, maxPromptDepth, maxPromptContainers)
}

func CanonicalPromptHash(prompt []byte) ([]byte, error) {
	return hashCanonicalJSON(prompt, maxPromptDepth, maxPromptContainers)
}

func CanonicalizeCommittedPrompt(data []byte) ([]byte, error) {
	return canonicalizePrompt(data, legacyPromptDepth, len(data))
}

func canonicalizePrompt(data []byte, maxDepth, maxContainers int) ([]byte, error) {
	prompt, err := readPromptJSON(data, maxDepth, maxContainers)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := prompt.writeCanonical(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type PromptCommitment struct {
	Hash            []byte
	TokenLimit      *uint64
	HasRequestShape bool
}

func InspectPromptCommitment(data []byte, enforceShape bool) (PromptCommitment, error) {
	depth, containers := legacyPromptDepth, len(data)
	if enforceShape {
		depth, containers = maxPromptDepth, maxPromptContainers
	}
	prompt, err := readPromptJSON(data, depth, containers)
	if err != nil {
		return PromptCommitment{}, err
	}
	digest, err := prompt.digest()
	if err != nil {
		return PromptCommitment{}, err
	}
	return PromptCommitment{
		Hash:            digest,
		TokenLimit:      prompt.tokenLimit(),
		HasRequestShape: data[prompt.start] == '{' || data[prompt.start] == 'n',
	}, nil
}

func hashCanonicalJSON(data []byte, maxDepth, maxContainers int) ([]byte, error) {
	prompt, err := readPromptJSON(data, maxDepth, maxContainers)
	if err != nil {
		return nil, err
	}
	return prompt.digest()
}

func (p *promptJSON) digest() ([]byte, error) {
	h := sha256.New()
	out := bufio.NewWriter(h)
	if err := p.writeCanonical(out); err != nil {
		return nil, err
	}
	if err := out.Flush(); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func JSONNumericFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		number, err := v.Float64()
		return number, err == nil
	case string:
		number, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return number, err == nil
	default:
		return 0, false
	}
}

func JSONNumericUint64(value any) (uint64, bool) {
	switch v := value.(type) {
	case float64:
		if v < 0 || v != float64(uint64(v)) {
			return 0, false
		}
		return uint64(v), true
	case uint64:
		return v, true
	case int:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	case int64:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < 0 {
			return 0, false
		}
		return uint64(n), true
	default:
		return 0, false
	}
}
