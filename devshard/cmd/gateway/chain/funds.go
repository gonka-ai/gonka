package chain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"devshard/cmd/gateway/internal/safemath"
)

// holdMargin keeps a hold past the signed tx TTL, because the chain judges that TTL by block time, which a stalled chain leaves far behind this process's clock. See README.md, "Funds reservation".
const holdMargin = 10 * time.Minute

// insufficientFundsText is the bank error's text, the only sign of a lock-funds failure once the chain has wrapped it.
const insufficientFundsText = "insufficient funds"

// fundsLedger keeps the creates this process has in flight per signer; the chain only sees them once they commit. See README.md, "Funds reservation".
type fundsLedger struct {
	mu      sync.Mutex
	signers map[string]*signerFunds
}

type signerFunds struct {
	mu    sync.Mutex
	holds []*hold
}

// hold is the cost of one create that may still land.
type hold struct {
	signer  *signerFunds
	cost    uint64
	have    uint64
	expires time.Time
	hash    string
}

func (l *fundsLedger) forSigner(address string) *signerFunds {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.signers == nil {
		l.signers = map[string]*signerFunds{}
	}
	funds, ok := l.signers[address]
	if !ok {
		funds = &signerFunds{}
		l.signers[address] = funds
	}
	return funds
}

func (l *fundsLedger) all() []*signerFunds {
	l.mu.Lock()
	defer l.mu.Unlock()
	funds := make([]*signerFunds, 0, len(l.signers))
	for _, f := range l.signers {
		funds = append(funds, f)
	}
	return funds
}

// reserveFunds holds cost against the creator's spendable balance, or refuses with a WalletUnderfundedError that counts the holds already taken.
func (c *TxClient) reserveFunds(ctx context.Context, creator string, cost uint64) (*hold, error) {
	funds := c.ledger.forSigner(creator)
	funds.mu.Lock()
	defer funds.mu.Unlock()
	now := c.now()
	var reserved uint64
	live := funds.holds[:0]
	for _, h := range funds.holds {
		if now.After(h.expires) {
			continue
		}
		live = append(live, h)
		reserved = safemath.AddSaturatingUint64(reserved, h.cost)
	}
	funds.holds = live
	have, err := c.transport.SpendableBalance(ctx, creator, EscrowDenom)
	if err != nil {
		return nil, err
	}
	need := safemath.AddSaturatingUint64(reserved, cost)
	if have < need {
		return nil, &WalletUnderfundedError{Address: creator, Have: have, Need: need}
	}
	taken := &hold{signer: funds, cost: cost, have: have, expires: now.Add(UnorderedTxTTL + holdMargin)}
	funds.holds = append(funds.holds, taken)
	return taken, nil
}

// bind names the tx a hold stands for, so a later commit lookup can free it, and ends the hold margin after the tx's own TTL.
func (h *hold) bind(txHash string, ttl time.Time) {
	h.signer.mu.Lock()
	defer h.signer.mu.Unlock()
	h.hash = txHash
	h.expires = ttl.Add(holdMargin)
}

// release frees the hold; it is safe to call twice.
func (h *hold) release() {
	h.signer.mu.Lock()
	defer h.signer.mu.Unlock()
	h.signer.remove(func(other *hold) bool { return other == h })
}

// releaseCommitted frees the hold of a tx found committed, whichever signer took it.
func (l *fundsLedger) releaseCommitted(txHash string) {
	for _, funds := range l.all() {
		funds.mu.Lock()
		funds.remove(func(h *hold) bool { return strings.EqualFold(h.hash, txHash) })
		funds.mu.Unlock()
	}
}

func (s *signerFunds) remove(match func(*hold) bool) {
	kept := s.holds[:0]
	for _, h := range s.holds {
		if !match(h) {
			kept = append(kept, h)
		}
	}
	s.holds = kept
}

// underfundedAfterFailure turns a create the chain refused or failed for lack of funds into the wallet-underfunded error, keeping failure in the chain; any other failure comes back unchanged. The balance seen at reservation stands in when the re-read fails.
func (c *TxClient) underfundedAfterFailure(ctx context.Context, creator string, held *hold, failure error) error {
	if !lacksFunds(failure) {
		return failure
	}
	have, err := c.transport.SpendableBalance(ctx, creator, EscrowDenom)
	if err != nil {
		have = held.have
	}
	return fmt.Errorf("%w: %w", &WalletUnderfundedError{Address: creator, Have: have, Need: held.cost}, failure)
}

// lacksFunds reports a failed create the wallet could not pay for: a committed failure with the SDK's insufficient-funds code, or any failure whose text says so. See README.md, "Funds reservation".
func lacksFunds(failure error) bool {
	var failed *txFailedError
	if errors.As(failure, &failed) && failed.result.Codespace == sdkerrors.ErrInsufficientFunds.Codespace() && failed.result.Code == sdkerrors.ErrInsufficientFunds.ABCICode() {
		return true
	}
	return strings.Contains(strings.ToLower(failure.Error()), insufficientFundsText)
}
