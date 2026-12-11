package chain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

const (
	createAmount = 1_000_000
	waitLimit    = 5 * time.Second
)

func createCommitting(t *testing.T, client *TxClient, transport *fakeTransport, result TxResult) (hash string, err error) {
	t.Helper()
	_, err = client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, func(txHash string) error {
		hash = txHash
		transport.setTx(txHash, result)
		return nil
	})
	return hash, err
}

func createLeftPending(t *testing.T, client *TxClient) (hash string) {
	t.Helper()
	_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, func(txHash string) error {
		hash = txHash
		return nil
	})
	if err == nil {
		t.Fatal("CreateEscrow succeeded for a tx that never committed")
	}
	return hash
}

// Test flow:
//  1. Fund the wallet for exactly one create, and hold the first create inside onPrepared, after its reservation and before its broadcast.
//  2. Run a second create of the same size meanwhile.
//  3. Assert the second is refused with the wallet-underfunded error counting the first's cost as in flight.
//  4. Release the first and assert it completes, and the chain saw exactly one broadcast.
func TestConcurrentCreatesOnOneWalletBroadcastOnlyWhatItCanFund(t *testing.T) {
	const cost = createAmount + DefaultFeeAmount
	transport := newFakeTransport()
	transport.balance = cost
	client, _ := newClockedTxClient(t, transport)
	signer := fixedSigner(t)
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	prepared, proceed := make(chan struct{}), make(chan struct{})
	var releaseFirst sync.Once
	t.Cleanup(func() { releaseFirst.Do(func() { close(proceed) }) })
	first := make(chan error, 1)
	go func() {
		_, err := client.CreateEscrow(t.Context(), signer, createAmount, fixedModelID, func(txHash string) error {
			transport.setTx(txHash, escrowCreatedResult("42"))
			close(prepared)
			<-proceed
			return nil
		})
		first <- err
	}()
	select {
	case <-prepared:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the first create to reach onPrepared")
	}

	_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil)

	var underfunded *WalletUnderfundedError
	if !errors.As(err, &underfunded) || !errors.Is(err, ErrWalletUnderfunded) {
		t.Fatalf("second CreateEscrow = %v, want a WalletUnderfundedError", err)
	}
	if underfunded.Have != cost || underfunded.Need != 2*cost {
		t.Fatalf("have/need = %d/%d, want %d/%d", underfunded.Have, underfunded.Need, cost, 2*cost)
	}
	if len(transport.broadcasts()) != 0 {
		t.Fatalf("broadcasts = %d before the first create was released, want 0", len(transport.broadcasts()))
	}
	releaseFirst.Do(func() { close(proceed) })
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first CreateEscrow: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for the first create to finish")
	}
	if len(transport.broadcasts()) != 1 {
		t.Fatalf("broadcasts = %d, want exactly 1 for a wallet that funds one create", len(transport.broadcasts()))
	}
}

// Test flow:
//  1. Fund the wallet for exactly one create and run a first create that ends one of four ways that can never land or that has committed: it succeeds, the chain fails it, onPrepared fails, or CheckTx rejects it.
//  2. Move the clock on so the second create builds a different tx, then run it.
//  3. Assert the second is broadcast: the first create's reservation was freed.
func TestACreateThatEndedFreesItsReservation(t *testing.T) {
	testCases := []struct {
		name  string
		first func(t *testing.T, client *TxClient, transport *fakeTransport)
	}{
		{
			name: "succeeded",
			first: func(t *testing.T, client *TxClient, transport *fakeTransport) {
				if _, err := createCommitting(t, client, transport, escrowCreatedResult("42")); err != nil {
					t.Fatalf("first CreateEscrow: %v", err)
				}
			},
		},
		{
			name: "failed_on_chain",
			first: func(t *testing.T, client *TxClient, transport *fakeTransport) {
				if _, err := createCommitting(t, client, transport, TxResult{Code: 11, Codespace: "inference", RawLog: "model not found"}); err == nil {
					t.Fatal("want the chain failure")
				}
			},
		},
		{
			name: "intent_not_recorded",
			first: func(t *testing.T, client *TxClient, transport *fakeTransport) {
				_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, func(string) error { return errTransportRefused })
				if err == nil {
					t.Fatal("want the onPrepared failure")
				}
			},
		},
		{
			name: "rejected_at_checktx",
			first: func(t *testing.T, client *TxClient, transport *fakeTransport) {
				transport.broadcastErr = fmt.Errorf("%w: code=13", ErrTxRejected)
				if _, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil); !errors.Is(err, ErrTxRejected) {
					t.Fatalf("first CreateEscrow = %v, want ErrTxRejected", err)
				}
				transport.broadcastErr = nil
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			transport := newFakeTransport()
			transport.balance = createAmount + DefaultFeeAmount
			client, clock := newClockedTxClient(t, transport)
			testCase.first(t, client, transport)
			clock.Advance(time.Second)
			before := len(transport.broadcasts())

			_, err := createCommitting(t, client, transport, escrowCreatedResult("43"))
			if err != nil {
				t.Fatalf("second CreateEscrow: %v", err)
			}
			if got := len(transport.broadcasts()) - before; got != 1 {
				t.Fatalf("second create broadcasts = %d, want 1", got)
			}
		})
	}
}

type slowSigningTransport struct {
	*fakeTransport
	clock *fakeClock
}

func (s slowSigningTransport) Account(ctx context.Context, address string) (Account, error) {
	s.clock.Advance(signingDelay)
	return s.fakeTransport.Account(ctx, address)
}

const signingDelay = 30 * time.Second

// Test flow:
//  1. Fund the wallet for exactly one create and let a first create time out unconfirmed, with thirty seconds between its reservation and the signing of its tx.
//  2. Move the clock to the signed TTL plus the hold margin and assert a second create is refused, and nothing more is broadcast.
//  3. Move one nanosecond past it and assert the second now broadcasts.
func TestATimedOutCreateKeepsItsReservationUntilTheSignedTTLAndMarginPass(t *testing.T) {
	transport := newFakeTransport()
	transport.balance = createAmount + DefaultFeeAmount
	clock := newFakeClock(txClock)
	client, err := NewTxClient(Config{Transport: slowSigningTransport{transport, clock}, PollInterval: time.Millisecond, PollTimeout: time.Second, Now: clock.Now, Sleep: clock.Sleep})
	if err != nil {
		t.Fatalf("NewTxClient: %v", err)
	}
	createLeftPending(t, client)
	holdEnds := txClock.Add(signingDelay + UnorderedTxTTL + holdMargin)
	clock.Advance(holdEnds.Sub(clock.Now()))

	_, err = client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil)

	if !errors.Is(err, ErrWalletUnderfunded) {
		t.Fatalf("create while the first may still land = %v, want ErrWalletUnderfunded", err)
	}
	if len(transport.broadcasts()) != 1 {
		t.Fatalf("broadcasts = %d, want only the first", len(transport.broadcasts()))
	}
	clock.Advance(time.Nanosecond)

	if _, err := createCommitting(t, client, transport, escrowCreatedResult("43")); err != nil {
		t.Fatalf("create after the first tx's TTL and margin: %v", err)
	}
	if len(transport.broadcasts()) != 2 {
		t.Fatalf("broadcasts = %d, want 2 once the reservation lapsed", len(transport.broadcasts()))
	}
}

const staleMargin = time.Minute

// Test flow:
//  1. Fund the wallet for exactly one create and let a first create time out unconfirmed.
//  2. Move the clock a minute past its signed TTL, where a stalled chain can still commit it, and run a second create.
//  3. Assert the second is refused and nothing more is broadcast.
//  4. Commit the first tx, look it up, and assert the next create broadcasts.
func TestAStalledChainCanStillCommitACreateAMinuteAfterItsTTL(t *testing.T) {
	transport := newFakeTransport()
	transport.balance = createAmount + DefaultFeeAmount
	client, clock := newClockedTxClient(t, transport)
	hash := createLeftPending(t, client)
	clock.Advance(UnorderedTxTTL + staleMargin + time.Nanosecond)

	_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil)

	if !errors.Is(err, ErrWalletUnderfunded) {
		t.Fatalf("create a minute after the first tx's TTL = %v, want ErrWalletUnderfunded", err)
	}
	if len(transport.broadcasts()) != 1 {
		t.Fatalf("broadcasts = %d, want only the first", len(transport.broadcasts()))
	}
	transport.setTx(hash, escrowCreatedResult("42"))
	if _, err := client.TxCommitted(t.Context(), hash); err != nil {
		t.Fatalf("TxCommitted: %v", err)
	}

	if _, err := createCommitting(t, client, transport, escrowCreatedResult("43")); err != nil {
		t.Fatalf("create after the first tx committed: %v", err)
	}
}

// Test flow:
//  1. Fund the wallet for exactly one create and end a first create in two ways that leave its tx possibly landing: an unanswered broadcast, and a context cancelled while waiting for the commit.
//  2. Run a second create of the same size.
//  3. Assert it is refused with ErrWalletUnderfunded and nothing more is broadcast.
func TestACreateThatMayStillLandKeepsItsReservation(t *testing.T) {
	cancelledWait := func(t *testing.T, client *TxClient, transport *fakeTransport) {
		ctx, cancel := context.WithCancel(t.Context())
		_, err := client.CreateEscrow(ctx, fixedSigner(t), createAmount, fixedModelID, func(string) error {
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first CreateEscrow = %v, want context.Canceled", err)
		}
	}
	unansweredBroadcast := func(t *testing.T, client *TxClient, transport *fakeTransport) {
		transport.broadcastErr = errTransportRefused
		if _, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil); !errors.Is(err, errTransportRefused) {
			t.Fatalf("first CreateEscrow = %v, want the transport failure", err)
		}
		transport.broadcastErr = nil
	}
	cases := map[string]func(*testing.T, *TxClient, *fakeTransport){"context_cancelled_while_waiting": cancelledWait, "broadcast_unanswered": unansweredBroadcast}
	for name, first := range cases {
		t.Run(name, func(t *testing.T) {
			transport := newFakeTransport()
			transport.balance = createAmount + DefaultFeeAmount
			client, clock := newClockedTxClient(t, transport)
			first(t, client, transport)
			clock.Advance(time.Second)
			before := len(transport.broadcasts())

			_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil)

			if !errors.Is(err, ErrWalletUnderfunded) {
				t.Fatalf("second CreateEscrow = %v, want ErrWalletUnderfunded", err)
			}
			if got := len(transport.broadcasts()); got != before {
				t.Fatalf("broadcasts = %d, want %d: the second create must not reach the chain", got, before)
			}
		})
	}
}

// Test flow:
//  1. Fund the wallet for exactly one create and let a first create time out unconfirmed.
//  2. Commit the first tx and look it up the way reconcile does, by each of the lookups that find it.
//  3. Assert the next create broadcasts without waiting for the TTL.
func TestLookingUpACommittedTxFreesItsReservation(t *testing.T) {
	lookups := map[string]func(*TxClient, string) error{
		"GetTxEscrowID": func(c *TxClient, hash string) error {
			_, _, err := c.GetTxEscrowID(context.Background(), hash)
			return err
		},
		"TxCommitted": func(c *TxClient, hash string) error { _, err := c.TxCommitted(context.Background(), hash); return err },
	}
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			transport := newFakeTransport()
			transport.balance = createAmount + DefaultFeeAmount
			client, clock := newClockedTxClient(t, transport)
			hash := createLeftPending(t, client)
			clock.Advance(time.Second)
			if err := lookup(client, hash); !errors.Is(err, ErrTxNotFound) {
				t.Fatalf("lookup before the tx is on chain = %v, want ErrTxNotFound", err)
			}
			if _, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, nil); !errors.Is(err, ErrWalletUnderfunded) {
				t.Fatalf("create while the first may still land = %v, want ErrWalletUnderfunded", err)
			}
			transport.setTx(hash, escrowCreatedResult("42"))
			if err := lookup(client, hash); err != nil {
				t.Fatalf("lookup of the committed tx: %v", err)
			}

			if _, err := createCommitting(t, client, transport, escrowCreatedResult("43")); err != nil {
				t.Fatalf("create after the first tx was seen committed: %v", err)
			}
		})
	}
}

const mainnetLockFundsLog = "failed to execute message; message index: 0: failed to lock funds: spendable balance 66687498ngonka is smaller than 2500000000ngonka: insufficient funds [gonka-ai/cosmos-sdk@v0.53.3-ps21/x/bank/keeper/send.go:316]"

// Test flow:
//  1. Build a table of create outcomes: the in-block failure as the chain reports it (codespace undefined, code 1, the text in the log), the SDK's insufficient-funds code with no text, a CheckTx rejection for lack of funds, and two failures that are not about funds.
//  2. Run CreateEscrow against each.
//  3. Assert the funds outcomes carry the wallet-underfunded error with the cost as Need and the re-read balance as Have, and keep their other classification; the other failures do not.
func TestAnInsufficientFundsFailureIsReportedAsAnUnderfundedWallet(t *testing.T) {
	const cost = createAmount + DefaultFeeAmount
	testCases := []struct {
		name         string
		committed    *TxResult
		broadcastErr error
		wantWallet   bool
		wantRejected bool
	}{
		{name: "undefined_code_1_lock_funds", committed: &TxResult{Code: 1, Codespace: "undefined", RawLog: mainnetLockFundsLog}, wantWallet: true},
		{name: "sdk_insufficient_funds_code", committed: &TxResult{Code: 5, Codespace: "sdk", RawLog: "spendable balance is smaller"}, wantWallet: true},
		{name: "checktx_rejection", broadcastErr: fmt.Errorf("%w: broadcast tx failed code=5 codespace=sdk raw_log=insufficient funds to pay for fees", ErrTxRejected), wantWallet: true, wantRejected: true},
		{name: "checktx_rejection_other", broadcastErr: fmt.Errorf("%w: broadcast tx failed code=13 codespace=sdk raw_log=insufficient fee", ErrTxRejected), wantRejected: true},
		{name: "other_failure", committed: &TxResult{Code: 11, Codespace: "inference", RawLog: "model not found"}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			transport := newFakeTransport()
			transport.balance = cost
			transport.broadcastErr = testCase.broadcastErr
			client := newFakeTxClient(t, transport)

			_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, func(txHash string) error {
				if testCase.committed != nil {
					transport.setTx(txHash, *testCase.committed)
				}
				return nil
			})

			if err == nil {
				t.Fatal("want an error")
			}
			var underfunded *WalletUnderfundedError
			if got := errors.As(err, &underfunded) && errors.Is(err, ErrWalletUnderfunded); got != testCase.wantWallet {
				t.Fatalf("CreateEscrow = %v, wallet-underfunded = %v, want %v", err, got, testCase.wantWallet)
			}
			if testCase.wantWallet && (underfunded.Have != cost || underfunded.Need != cost) {
				t.Fatalf("have/need = %d/%d, want %d/%d", underfunded.Have, underfunded.Need, cost, cost)
			}
			if rejected := errors.Is(err, ErrTxRejected); rejected != testCase.wantRejected {
				t.Fatalf("CreateEscrow = %v, rejected = %v, want %v", err, rejected, testCase.wantRejected)
			}
		})
	}
}

// Test flow:
//  1. Fund the wallet above one create and make the balance read fail once the create is prepared.
//  2. Commit the create as failed for lack of funds.
//  3. Assert the wallet-underfunded error reports the balance read at reservation as Have, not 0.
func TestAnUnderfundedFailureReportsTheReservationBalanceWhenTheReReadFails(t *testing.T) {
	const cost = createAmount + DefaultFeeAmount
	transport := newFakeTransport()
	transport.balance = cost + 7
	client := newFakeTxClient(t, transport)

	_, err := client.CreateEscrow(t.Context(), fixedSigner(t), createAmount, fixedModelID, func(txHash string) error {
		transport.balanceErr = errTransportRefused
		transport.setTx(txHash, TxResult{Code: 1, Codespace: "undefined", RawLog: mainnetLockFundsLog})
		return nil
	})

	var underfunded *WalletUnderfundedError
	if !errors.As(err, &underfunded) {
		t.Fatalf("CreateEscrow = %v, want a WalletUnderfundedError", err)
	}
	if underfunded.Have != cost+7 || underfunded.Need != cost {
		t.Fatalf("have/need = %d/%d, want %d/%d", underfunded.Have, underfunded.Need, cost+7, cost)
	}
}
