package adminface

import (
	"net/http"
	"strings"

	"devshard/testenv/mockchain/store"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// PreservedSnapshotRequest installs a snapshot; null clears the override after the phase returns to Inference.
type PreservedSnapshotRequest struct {
	Snapshot *inferencetypes.PreservedNodesSnapshot `json:"snapshot"`
}

func handlePreservedSnapshot(st *store.Store) echo.HandlerFunc {
	return func(c echo.Context) error {
		var req PreservedSnapshotRequest
		if err := c.Bind(&req); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		if snapshot := req.Snapshot; snapshot != nil {
			if snapshot.EpisodeAnchorHeight <= 0 {
				return echo.NewHTTPError(http.StatusBadRequest, "episode_anchor_height must be positive")
			}
			for _, model := range snapshot.ModelPreservedNodes {
				if model == nil || strings.TrimSpace(model.ModelId) == "" {
					return echo.NewHTTPError(http.StatusBadRequest, "model_id is required")
				}
				for _, participant := range model.Participants {
					if participant == nil || strings.TrimSpace(participant.ParticipantId) == "" || len(participant.NodeIds) == 0 {
						return echo.NewHTTPError(http.StatusBadRequest, "participant_id and node_ids are required")
					}
					for _, node := range participant.NodeIds {
						if strings.TrimSpace(node) == "" {
							return echo.NewHTTPError(http.StatusBadRequest, "node_ids must not contain empty IDs")
						}
					}
				}
			}
		}
		st.SetPreservedNodesSnapshot(req.Snapshot)
		return c.JSON(http.StatusOK, map[string]bool{"found": req.Snapshot != nil})
	}
}
