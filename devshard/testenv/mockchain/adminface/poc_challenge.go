package adminface

import (
	"context"
	"net/http"

	"devshard/testenv/mockchain/store"

	"github.com/labstack/echo/v4"
)

const poCChallengePath = "/testenv/poc-challenge"

// PoCChallengeRequest sets a participant's generation flag in the mock chain.
type PoCChallengeRequest struct {
	Target     string `json:"target"`
	Generating bool   `json:"generating"`
}

// PatchPoCChallenge updates the open challenge for a configured participant.
func (c *Client) PatchPoCChallenge(ctx context.Context, req PoCChallengeRequest) error {
	return c.postJSON(ctx, poCChallengePath, req)
}

func handlePoCChallenge(st *store.Store) echo.HandlerFunc {
	return func(c echo.Context) error {
		var req PoCChallengeRequest
		if err := c.Bind(&req); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		if req.Target == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "target is required")
		}
		if !st.SetOpenPoCChallenge(req.Target, req.Generating) {
			return echo.NewHTTPError(http.StatusBadRequest, "unknown participant")
		}
		return c.NoContent(http.StatusNoContent)
	}
}
