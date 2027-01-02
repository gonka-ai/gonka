package verifier

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"common/chainoracle/blocks"

	"github.com/ethereum/go-ethereum/crypto"
)

var ErrStale = errors.New("blockoracle: stale header")

type Validator struct {
	Address []byte
	Power   int64
}

type ValidatorSet struct {
	ChainID    string
	validators []Validator
	byAddress  map[string]Validator
	totalPower int64
}

func NewValidatorSet(chainID string, validators []Validator) (*ValidatorSet, error) {
	if chainID == "" {
		return nil, errors.New("validator set: empty chain id")
	}
	if len(validators) == 0 {
		return nil, errors.New("validator set: empty")
	}
	vs := &ValidatorSet{
		ChainID:    chainID,
		validators: make([]Validator, 0, len(validators)),
		byAddress:  make(map[string]Validator, len(validators)),
	}
	for i, v := range validators {
		if len(v.Address) != 20 {
			return nil, fmt.Errorf("validator[%d]: address must be 20 bytes, got %d", i, len(v.Address))
		}
		if v.Power <= 0 {
			return nil, fmt.Errorf("validator[%d]: power must be > 0", i)
		}
		cp := Validator{Address: append([]byte(nil), v.Address...), Power: v.Power}
		key := hex.EncodeToString(cp.Address)
		if _, dup := vs.byAddress[key]; dup {
			return nil, fmt.Errorf("validator[%d]: duplicate address %s", i, key)
		}
		vs.byAddress[key] = cp
		vs.validators = append(vs.validators, cp)
		vs.totalPower += v.Power
	}
	return vs, nil
}

func (vs *ValidatorSet) TotalPower() int64 { return vs.totalPower }

func (vs *ValidatorSet) Len() int { return len(vs.validators) }

type Verifier struct {
	set *ValidatorSet
}

func New(set *ValidatorSet) *Verifier { return &Verifier{set: set} }

// See devshard/docs/chainoracle.md#verification.
func (v *Verifier) Verify(h *blocks.Header, lastHeight int64) error {
	if h == nil {
		return errors.New("verify: nil header")
	}
	if h.ChainID != v.set.ChainID {
		return fmt.Errorf("verify: chain id mismatch: got %q want %q", h.ChainID, v.set.ChainID)
	}
	if h.Height <= 0 {
		return fmt.Errorf("verify: non-positive height %d", h.Height)
	}
	if lastHeight > 0 && h.Height <= lastHeight {
		return fmt.Errorf("%w: got %d, last verified %d", ErrStale, h.Height, lastHeight)
	}
	if h.Commit.Height != h.Height {
		return fmt.Errorf("verify: commit height %d != header height %d", h.Commit.Height, h.Height)
	}
	if len(h.Commit.Signatures) == 0 {
		return errors.New("verify: empty commit")
	}

	canonical := blocks.CanonicalHeaderBytes(h)
	digest := sha256.Sum256(canonical)

	var accumulated int64
	seen := make(map[string]struct{}, len(h.Commit.Signatures))
	for i, sig := range h.Commit.Signatures {
		if len(sig.Signature) != 65 {
			return fmt.Errorf("verify: commit[%d]: signature must be 65 bytes, got %d", i, len(sig.Signature))
		}
		pubkey, err := crypto.Ecrecover(digest[:], sig.Signature)
		if err != nil {
			return fmt.Errorf("verify: commit[%d]: ecrecover: %w", i, err)
		}
		recovered, err := blocks.AddressBytes(pubkey)
		if err != nil {
			return fmt.Errorf("verify: commit[%d]: address: %w", i, err)
		}
		if !bytes.Equal(recovered, sig.ValidatorAddress) {
			return fmt.Errorf("verify: commit[%d]: signer address mismatch: recovered %x, claimed %x",
				i, recovered, sig.ValidatorAddress)
		}
		key := hex.EncodeToString(recovered)
		val, ok := v.set.byAddress[key]
		if !ok {
			return fmt.Errorf("verify: commit[%d]: validator %s not in pinned set", i, key)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("verify: commit[%d]: duplicate signature from %s", i, key)
		}
		seen[key] = struct{}{}
		accumulated += val.Power
	}

	if 3*accumulated <= 2*v.set.totalPower {
		return fmt.Errorf("verify: insufficient voting power: %d of %d (need > 2/3)",
			accumulated, v.set.totalPower)
	}
	return nil
}

func (v *Verifier) ChainID() string { return v.set.ChainID }
