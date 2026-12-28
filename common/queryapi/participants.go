package queryapi

import (
	"context"
	"net/http"
	"time"

	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"

	"common/queryapi/gen"
)

// allParticipantsRead shares one scan of every participant between all callers
// of GET /v1/participants.
//
// The scan reads each participant record and its balances, page by page, and
// on a large chain takes the node several seconds. So the answer is kept for
// longer than a block, see participantsLifetime, and the response carries the
// block height it was read at. While a new scan runs, callers get the previous
// answer.
//
// A caller with no answer to reuse waits for the scan for 20 seconds, twice
// what the scan takes on a healthy node, and is then told the chain is busy.
// The scan goes on and its answer is there for the next caller.
var allParticipantsRead = sharedReadConfig{
	fresh:      participantsKeepMax,
	usable:     2 * participantsKeepMax,
	retry:      5 * time.Second,
	loadLimit:  2 * time.Minute,
	callerWait: 20 * time.Second,
	slots:      1,
	slotWait:   2 * time.Second,
	maxWaiting: 1,
	maxKeys:    1,
}

const (
	// participantsKeepPerScan: the answer is kept for this many times the scan
	// that produced it took. It bounds the share of the node's time this
	// route can take to about one part in thirty, whatever the chain's size.
	participantsKeepPerScan = 30
	// participantsKeepMin is below a block time, so on a small chain, where a
	// scan takes milliseconds, a caller that reads, acts and reads again
	// after the next block sees its change.
	participantsKeepMin = time.Second
	participantsKeepMax = 5 * time.Minute
)

// participantsLifetime keeps one scan's answer in proportion to what the scan
// cost: a scan of 6 to 9 seconds gives 3 to 4.5 minutes, a test chain gets the
// minimum. A scan slowed by a loaded node is kept longer, up to the maximum.
//
// When the scan took a second or more, the previous answer stays usable for as
// long again while one scan refreshes it, so callers do not wait for the scan.
// A quicker scan is simply waited for: on a small chain no caller is given an
// answer older than its fresh time.
func participantsLifetime(_ gen.ParticipantsResponse, took time.Duration) (fresh, usable time.Duration, ok bool) {
	fresh = participantsKeepPerScan * took
	if fresh < participantsKeepMin {
		fresh = participantsKeepMin
	}
	if fresh > participantsKeepMax {
		fresh = participantsKeepMax
	}
	usable = fresh
	if took >= time.Second {
		usable = 2 * fresh
	}
	return fresh, usable, true
}

// See: decentralized-api/internal/server/public/get_participants_handler.go:264
func (h *Handlers) GetParticipants(ctx echo.Context) error {
	resp, err := h.allParticipants.get(ctx.Request().Context(), "all", h.scanParticipants)
	if err != nil {
		return sharedReadError(ctx, err)
	}
	return ctx.JSON(http.StatusOK, resp)
}

// scanParticipants reads every participant with its balance from the chain.
func (h *Handlers) scanParticipants(ctx context.Context) (gen.ParticipantsResponse, error) {
	var participants []gen.ParticipantDto
	var blockHeight int64
	var nextKey []byte

	qc := h.chain.InferenceQueryClient()
	for {
		// Over CometBFT RPC the client does not pass the context to the call,
		// so the scan checks it itself before each page. Past the deadline it
		// stops here and sends the node no further page.
		if err := ctx.Err(); err != nil {
			return gen.ParticipantsResponse{}, err
		}
		resp, err := qc.ParticipantsWithBalances(ctx,
			&inferencetypes.QueryParticipantsWithBalancesRequest{
				Pagination: &query.PageRequest{Key: nextKey, Limit: 1000},
			},
		)
		if err != nil {
			return gen.ParticipantsResponse{}, err
		}
		if blockHeight == 0 {
			blockHeight = resp.BlockHeight
		}
		for _, pwb := range resp.Participants {
			balance := balanceNGonka(pwb.Balances)
			participants = append(participants, gen.ParticipantDto{
				Id:          pwb.Participant.Address,
				Url:         pwb.Participant.InferenceUrl,
				CoinsOwed:   pwb.Participant.CoinBalance,
				Balance:     balance,
				VotingPower: int64(pwb.Participant.Weight),
			})
		}
		if resp.Pagination == nil || len(resp.Pagination.NextKey) == 0 {
			break
		}
		nextKey = resp.Pagination.NextKey
	}

	return gen.ParticipantsResponse{
		Participants: participants,
		BlockHeight:  blockHeight,
	}, nil
}

// See: decentralized-api/internal/server/public/get_participants_handler.go:72
func (h *Handlers) GetParticipant(ctx echo.Context, address string) error {
	resp, err := h.chain.InferenceQueryClient().AccountByAddress(
		ctx.Request().Context(),
		&inferencetypes.QueryAccountByAddressRequest{Address: address},
	)
	if err != nil {
		return grpcErrorToHTTP(err)
	}
	if resp == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Account not found")
	}
	return ctx.JSON(http.StatusOK, gen.AccountDto{
		Pubkey:  resp.Pubkey,
		Balance: resp.Balance,
		Denom:   resp.Denom,
	})
}
