package adminface

import (
	"context"
	"net/http"

	"devshard/testenv/mockchain/store"

	"github.com/labstack/echo/v4"
)

type PoCChallengeRequest struct {
	Target     string `json:"target"`
	Generating bool   `json:"generating"`
}

func (c *Client) PatchPoCChallenge(ctx context.Context, req PoCChallengeRequest) error {
	return c.postJSON(ctx, "/testenv/poc-challenge", req)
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
		st.SetOpenPoCChallenge(req.Target, req.Generating)
		return c.NoContent(http.StatusNoContent)
	}
}
