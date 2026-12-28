// Package chain builds/signs/broadcasts gonka escrow transactions and
// observes chain phase state.
package chain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"devshard/cmd/gateway/internal/safemath"
	"devshard/gatewayprotocol/settlement"
	"devshard/signing"
)

// See README.md, "Transaction encoding".
const (
	intentEscrowCreate     = "escrow create"
	intentSettle           = "settle"
	intentRegisterInstance = "register instance"

	DefaultFeeDenom          = EscrowDenom
	DefaultFeeAmount         = uint64(1_000_000)
	DefaultGasLimit          = uint64(700_000)
	DefaultRegistryFeeAmount = uint64(300_000)
	DefaultRegistryGasLimit  = uint64(300_000)
	DefaultPollInterval      = 2 * time.Second
	DefaultPollTimeout       = 45 * time.Second
	DefaultCallTimeout       = 10 * time.Second
	UnorderedTxTTL           = 9 * time.Minute

	EscrowDenom = "ngonka"
)

// ErrWalletUnderfunded marks a create the wallet cannot pay for: refused before it was prepared, or failed on chain for lack of funds.
var ErrWalletUnderfunded = errors.New("wallet cannot pay for the escrow")

// WalletUnderfundedError names the wallet and the shortfall of a refused create; before broadcast, Need also counts the creates already in flight from the same wallet.
type WalletUnderfundedError struct {
	Address string
	Have    uint64
	Need    uint64
}

func (e *WalletUnderfundedError) Error() string {
	return fmt.Sprintf("%s: %s holds %d%s, needs %d", ErrWalletUnderfunded, e.Address, e.Have, EscrowDenom, e.Need)
}

func (e *WalletUnderfundedError) Unwrap() error { return ErrWalletUnderfunded }

// ErrTxNotFound marks a tx absent from the chain, which is not terminal; ErrTxRejected marks one the node refused at CheckTx, which can never land. See README.md, "Transaction encoding".
var (
	ErrTxNotFound = errors.New("tx not found on chain")
	ErrTxRejected = errors.New("tx rejected at CheckTx")
)

// TxClient owns the transaction envelope and the intent hook; the transport underneath is interchangeable, which keeps its tests off a connection.
type TxClient struct {
	transport         Transport
	feeDenom          string
	feeAmount         uint64
	gasLimit          uint64
	registryFeeAmount uint64
	registryGasLimit  uint64
	pollInterval      time.Duration
	pollTimeout       time.Duration
	now               func() time.Time
	sleep             func(ctx context.Context, d time.Duration) error
	narrator          settlementNarrator
	ledger            fundsLedger
}

// Config configures a TxClient. Zero-value fee/gas/poll/call-timeout/clock fields take package defaults; Transport is required, and each of its calls runs under CallTimeout.
type Config struct {
	Transport         Transport
	FeeDenom          string
	FeeAmount         uint64
	GasLimit          uint64
	RegistryFeeAmount uint64
	RegistryGasLimit  uint64
	PollInterval      time.Duration
	PollTimeout       time.Duration
	CallTimeout       time.Duration
	Now               func() time.Time
	Sleep             func(ctx context.Context, d time.Duration) error
	Narrator          settlementNarrator
}

// settlementNarrator is satisfied by *journal.Journal; chain never imports it. See README.md, "Boundaries".
type settlementNarrator interface {
	SettleBroadcast(escrowID, txHash, settler string)
}

// The tags are what the operator API returns; without them these are the only responses rendered with Go field names.
type CreateEscrowResult struct {
	EscrowID uint64 `json:"escrow_id"`
	TxHash   string `json:"tx_hash"`
	Creator  string `json:"creator"`
}

type SettleEscrowResult struct {
	EscrowID uint64 `json:"escrow_id"`
	TxHash   string `json:"tx_hash"`
	Settler  string `json:"settler"`
}

// NewTxClient validates cfg and applies defaults for unset fields; it errors only when no transport is given.
func NewTxClient(cfg Config) (*TxClient, error) {
	if cfg.Transport == nil {
		return nil, fmt.Errorf("chain transport is required")
	}
	feeDenom := strings.TrimSpace(cfg.FeeDenom)
	if feeDenom == "" {
		feeDenom = DefaultFeeDenom
	}
	feeAmount := cfg.FeeAmount
	if feeAmount == 0 {
		feeAmount = DefaultFeeAmount
	}
	gasLimit := cfg.GasLimit
	if gasLimit == 0 {
		gasLimit = DefaultGasLimit
	}
	registryFeeAmount := cfg.RegistryFeeAmount
	if registryFeeAmount == 0 {
		registryFeeAmount = DefaultRegistryFeeAmount
	}
	registryGasLimit := cfg.RegistryGasLimit
	if registryGasLimit == 0 {
		registryGasLimit = DefaultRegistryGasLimit
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	pollTimeout := cfg.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = DefaultPollTimeout
	}
	callTimeout := cfg.CallTimeout
	if callTimeout <= 0 {
		callTimeout = DefaultCallTimeout
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	return &TxClient{
		transport:         deadlineTransport{transport: cfg.Transport, timeout: callTimeout},
		feeDenom:          feeDenom,
		feeAmount:         feeAmount,
		gasLimit:          gasLimit,
		registryFeeAmount: registryFeeAmount,
		registryGasLimit:  registryGasLimit,
		pollInterval:      pollInterval,
		pollTimeout:       pollTimeout,
		now:               now,
		sleep:             sleep,
		narrator:          cfg.Narrator,
	}, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// CreateEscrow builds, signs and broadcasts a MsgCreateDevshardEscrow tx; onPrepared records the hash before the irreversible broadcast. See README.md, "Transaction encoding".
func (c *TxClient) CreateEscrow(ctx context.Context, signer *signing.Secp256k1Signer, amount uint64, modelID string, onPrepared func(txHash string) error) (CreateEscrowResult, error) {
	if signer == nil {
		return CreateEscrowResult{}, fmt.Errorf("signer is required")
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return CreateEscrowResult{}, fmt.Errorf("model_id is required")
	}
	if amount == 0 {
		return CreateEscrowResult{}, fmt.Errorf("amount is required")
	}
	creator := signer.Address()
	held, err := c.reserveFunds(ctx, creator, c.createCost(amount))
	if err != nil {
		return CreateEscrowResult{}, err
	}
	parameters, err := c.signingFor(ctx, signer)
	if err != nil {
		held.release()
		return CreateEscrowResult{}, err
	}
	txBytes, err := buildCreateEscrowTx(parameters, amount, modelID)
	if err != nil {
		held.release()
		return CreateEscrowResult{}, err
	}
	held.bind(txHashFromBytes(txBytes), parameters.ttl)
	prepared := false
	txHash, err := c.broadcastPrepared(ctx, txBytes, intentEscrowCreate, func(txHash string) error {
		if onPrepared != nil {
			if err := onPrepared(txHash); err != nil {
				return err
			}
		}
		prepared = true
		return nil
	})
	if err != nil {
		rejected := errors.Is(err, ErrTxRejected)
		// A create the chain refused or that was never recorded cannot land; any other broadcast error is ambiguous, so its hold stays until the TTL.
		if !prepared || rejected {
			held.release()
		}
		if rejected {
			err = c.underfundedAfterFailure(ctx, creator, held, err)
		}
		return CreateEscrowResult{}, err
	}
	escrowID, err := c.waitForCreatedEscrowID(ctx, txHash)
	var failed *txFailedError
	switch {
	case err == nil:
		held.release()
		return CreateEscrowResult{EscrowID: escrowID, TxHash: txHash, Creator: creator}, nil
	case errors.As(err, &failed):
		held.release()
		err = c.underfundedAfterFailure(ctx, creator, held, err)
	}
	return CreateEscrowResult{}, err
}

// createCost is the amount plus the fee when both are paid in the escrow denom.
func (c *TxClient) createCost(amount uint64) uint64 {
	if c.feeDenom != EscrowDenom {
		return amount
	}
	return safemath.AddSaturatingUint64(amount, c.feeAmount)
}

// SettleEscrow builds, signs, broadcasts and confirms a MsgSettleDevshardEscrow tx; unlike CreateEscrow it waits for the commit. See README.md, "Transaction encoding".
func (c *TxClient) SettleEscrow(ctx context.Context, signer *signing.Secp256k1Signer, input settlement.Message, onPrepared func(txHash string) error) (SettleEscrowResult, error) {
	if signer == nil {
		return SettleEscrowResult{}, fmt.Errorf("signer is required")
	}
	if input.EscrowID == 0 {
		return SettleEscrowResult{}, fmt.Errorf("escrow_id is required")
	}
	settler := signer.Address()
	parameters, err := c.signingFor(ctx, signer)
	if err != nil {
		return SettleEscrowResult{}, err
	}
	txBytes, err := buildSettleEscrowTx(parameters, settler, input)
	if err != nil {
		return SettleEscrowResult{}, err
	}
	txHash, err := c.broadcastPrepared(ctx, txBytes, intentSettle, onPrepared)
	if err != nil {
		return SettleEscrowResult{}, err
	}
	if c.narrator != nil {
		c.narrator.SettleBroadcast(strconv.FormatUint(input.EscrowID, 10), txHash, settler)
	}
	// Waiting is what makes the result mean "settled": the caller destroys the means to retry.
	if err := c.waitForCommit(ctx, txHash); err != nil {
		return SettleEscrowResult{}, fmt.Errorf("awaiting settlement commit for tx %s: %w", txHash, err)
	}
	return SettleEscrowResult{EscrowID: input.EscrowID, TxHash: txHash, Settler: settler}, nil
}

func (c *TxClient) signingFor(ctx context.Context, signer *signing.Secp256k1Signer) (txSigning, error) {
	chainID, err := c.resolveChainID(ctx)
	if err != nil {
		return txSigning{}, err
	}
	account, err := c.transport.Account(ctx, signer.Address())
	if err != nil {
		return txSigning{}, err
	}
	return txSigning{
		signer:        signer,
		chainID:       chainID,
		accountNumber: account.Number,
		feeDenom:      c.feeDenom,
		feeAmount:     c.feeAmount,
		gasLimit:      c.gasLimit,
		ttl:           c.now().Add(UnorderedTxTTL),
	}, nil
}

func (c *TxClient) broadcastPrepared(ctx context.Context, txBytes []byte, intent string, onPrepared func(txHash string) error) (string, error) {
	txHash := txHashFromBytes(txBytes)
	if onPrepared != nil {
		if err := onPrepared(txHash); err != nil {
			return "", fmt.Errorf("record %s intent before broadcast: %w", intent, err)
		}
	}
	nodeHash, err := c.transport.Broadcast(ctx, txBytes)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(nodeHash, txHash) {
		return "", fmt.Errorf("tx hash mismatch: precomputed %s, node returned %s", txHash, nodeHash)
	}
	return txHash, nil
}

func (c *TxClient) resolveChainID(ctx context.Context) (string, error) {
	return c.transport.ChainID(ctx)
}

// GetTxEscrowID reports found=false when the tx committed and failed; a transport failure is neither that nor ErrTxNotFound. See README.md, "Transaction encoding".
func (c *TxClient) GetTxEscrowID(ctx context.Context, txHash string) (uint64, bool, error) {
	result, found, err := c.transport.Tx(ctx, txHash)
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, ErrTxNotFound
	}
	c.ledger.releaseCommitted(txHash)
	if result.Code != 0 {
		return 0, false, nil // tx committed but failed -> no escrow created
	}
	if escrowID, held := result.createdEscrowID(); held {
		return escrowID, true, nil
	}
	return 0, false, fmt.Errorf("tx %s committed but escrow_id event was not found", txHash)
}

// TxCommitted reports whether a transaction reached the chain and succeeded there. See README.md, "Transaction encoding".
func (c *TxClient) TxCommitted(ctx context.Context, txHash string) (succeeded bool, err error) {
	result, found, err := c.transport.Tx(ctx, txHash)
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrTxNotFound
	}
	c.ledger.releaseCommitted(txHash)
	return result.Code == 0, nil
}

// errUnconfirmed says what the caller must not conclude. See README.md, "Transaction encoding".
func errUnconfirmed(txHash string, within time.Duration) error {
	return fmt.Errorf("tx %s was broadcast but not confirmed within %s; its commitment is kept and reconciled, so do not create another", txHash, within)
}

// awaitTx polls until a committed tx satisfies ready, pollTimeout elapses, or ctx is done. See README.md, "Transaction encoding".
func (c *TxClient) awaitTx(ctx context.Context, txHash string, ready func(TxResult) bool) (TxResult, error) {
	deadline := c.now().Add(c.pollTimeout)
	var lastErr error
	for {
		result, found, err := c.transport.Tx(ctx, txHash)
		switch {
		case err != nil:
			lastErr = err
		case !found:
			lastErr = fmt.Errorf("tx %s is not visible on chain yet", txHash)
		case result.Code != 0:
			return TxResult{}, &txFailedError{hash: txHash, result: result}
		case ready(result):
			return result, nil
		default:
			lastErr = fmt.Errorf("tx %s committed but is not yet complete", txHash)
		}
		if c.now().After(deadline) {
			if lastErr != nil {
				return TxResult{}, fmt.Errorf("%w: %w", errUnconfirmed(txHash, c.pollTimeout), lastErr)
			}
			return TxResult{}, errUnconfirmed(txHash, c.pollTimeout)
		}
		if err := c.sleep(ctx, c.pollInterval); err != nil {
			return TxResult{}, err
		}
	}
}

// txFailedError is a tx that committed with a non-zero code.
type txFailedError struct {
	hash   string
	result TxResult
}

func (e *txFailedError) Error() string {
	return fmt.Sprintf("tx %s failed code=%d codespace=%s raw_log=%s", e.hash, e.result.Code, e.result.Codespace, e.result.RawLog)
}

func (c *TxClient) waitForCreatedEscrowID(ctx context.Context, txHash string) (uint64, error) {
	committed, err := c.awaitTx(ctx, txHash, func(response TxResult) bool {
		_, found := response.createdEscrowID()
		return found
	})
	if err != nil {
		return 0, err
	}
	escrowID, _ := committed.createdEscrowID()
	return escrowID, nil
}

// waitForCommit reports that a transaction executed, not merely that it was accepted.
func (c *TxClient) waitForCommit(ctx context.Context, txHash string) error {
	_, err := c.awaitTx(ctx, txHash, func(TxResult) bool { return true })
	return err
}

func (r TxResult) createdEscrowID() (uint64, bool) {
	if id, ok := createdEscrowIDFromEvents(r.Events); ok {
		return id, true
	}
	return 0, false
}

func createdEscrowIDFromEvents(events []TxEvent) (uint64, bool) {
	for _, event := range events {
		if event.Type != "devshard_escrow_created" {
			continue
		}
		for _, attr := range event.Attributes {
			if attr.Key != "escrow_id" {
				continue
			}
			id, err := strconv.ParseUint(attr.Value, 10, 64)
			if err == nil && id > 0 {
				return id, true
			}
		}
	}
	return 0, false
}
