package gatewayphase

import (
	"context"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
)

type Config struct {
	BlockHeight           int64
	EpochIndex            uint64
	PoCStartBlockHeight   int64
	Phase                 string
	ConfirmationPoCActive bool
	Participants          []Participant
	Live                  func() Config
	Source                Source
	Schedule              *Schedule
}

type Participant struct {
	Address      string
	InferenceURL string
	Models       []string
	PoCWeight    uint64
	Preserved    bool
}

type State struct {
	BlockHeight         int64
	EpochIndex          uint64
	PoCStartBlockHeight int64
	Participants        []Participant
}

type Source func(ctx context.Context) (State, error)

const participantPoCWeight = 10_000_000

func (p Participant) render() map[string]any {
	models := p.Models
	if len(models) == 0 {
		models = []string{"stub-model"}
	}
	nodes := make([]any, 0, len(models))
	for range models {
		nodes = append(nodes, map[string]any{
			"ml_nodes": []any{map[string]any{
				"node_id":             p.Address + "-node",
				"timeslot_allocation": []bool{true, p.Preserved},
				"poc_weight":          fmt.Sprintf("%d", p.PoCWeight),
			}},
		})
	}
	return map[string]any{
		"index":         p.Address,
		"inference_url": p.InferenceURL,
		"models":        models,
		"ml_nodes":      nodes,
	}
}

func (p Participant) renderSourced() map[string]any {
	return map[string]any{
		"index":         p.Address,
		"inference_url": p.InferenceURL,
		"ml_nodes": []any{map[string]any{"ml_nodes": []any{map[string]any{
			"node_id":             p.Address + "-ml",
			"timeslot_allocation": []bool{true, false},
			"poc_weight":          fmt.Sprintf("%d", participantPoCWeight),
		}}}},
	}
}

func phaseOf(cfg Config) string {
	if cfg.Phase == "" {
		return PhaseInference
	}
	return cfg.Phase
}

func withDefaults(cfg Config) Config {
	if cfg.BlockHeight == 0 {
		cfg.BlockHeight = 150
	}
	if cfg.EpochIndex == 0 {
		cfg.EpochIndex = 1
	}
	if cfg.PoCStartBlockHeight == 0 {
		cfg.PoCStartBlockHeight = cfg.BlockHeight - 50
	}
	return cfg
}

// See devshard/docs/testenv.md#tracing-and-gateway-stubs.
func Mount(g *echo.Group, mounted Config) {
	if g == nil {
		return
	}
	cfg := withDefaults(mounted)
	schedule := mounted.Schedule
	if schedule == nil && mounted.Live == nil {
		schedule = NewSchedule(nil)
	}
	current := func(ctx context.Context) (Config, error) {
		switch {
		case mounted.Live != nil:
			return withDefaults(mounted.Live()), nil
		case mounted.Source != nil:
			st, err := mounted.Source(ctx)
			if err != nil {
				return Config{}, err
			}
			return Config{BlockHeight: st.BlockHeight, EpochIndex: st.EpochIndex, PoCStartBlockHeight: st.PoCStartBlockHeight, Participants: st.Participants}, nil
		default:
			return cfg, nil
		}
	}
	g.GET("/v1/epochs/latest", func(c echo.Context) error {
		cfg, err := current(c.Request().Context())
		if err != nil {
			return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
		}
		step := Step{Phase: phaseOf(cfg)}
		if cfg.ConfirmationPoCActive {
			step.ConfirmationPoCPhase = ConfirmationPoCGeneration
		}
		if schedule != nil {
			step = schedule.Current()
		}
		body := map[string]any{
			"block_height": fmt.Sprintf("%d", cfg.BlockHeight),
			"phase":        step.Phase,
			"latest_epoch": map[string]any{
				"index":                  fmt.Sprintf("%d", cfg.EpochIndex),
				"poc_start_block_height": fmt.Sprintf("%d", cfg.PoCStartBlockHeight),
			},
			"epoch_stages": map[string]any{
				"epoch_index":        fmt.Sprintf("%d", cfg.EpochIndex),
				"set_new_validators": fmt.Sprintf("%d", cfg.BlockHeight+30),
				"next_poc_start":     fmt.Sprintf("%d", cfg.BlockHeight+50),
			},
			"next_epoch_stages": map[string]any{
				"epoch_index":        fmt.Sprintf("%d", cfg.EpochIndex+1),
				"set_new_validators": fmt.Sprintf("%d", cfg.BlockHeight+450),
			},
			"is_confirmation_poc_active": step.ConfirmationPoCActive(),
		}
		if schedule != nil && step.ConfirmationPoCActive() {
			body["active_confirmation_poc_event"] = map[string]any{
				"phase":          step.ConfirmationPoCPhase,
				"trigger_height": fmt.Sprintf("%d", cfg.BlockHeight),
			}
		}
		return c.JSON(http.StatusOK, body)
	})
	g.GET("/v1/epochs/current/participants", func(c echo.Context) error {
		cfg, err := current(c.Request().Context())
		if err != nil {
			return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
		}
		participants := make([]any, 0, len(cfg.Participants))
		for _, participant := range cfg.Participants {
			if mounted.Source != nil && mounted.Live == nil {
				participants = append(participants, participant.renderSourced())
			} else {
				participants = append(participants, participant.render())
			}
		}
		return c.JSON(http.StatusOK, map[string]any{
			"active_participants": map[string]any{
				"participants": participants,
			},
		})
	})
	if schedule == nil {
		return
	}
	g.GET("/testenv/phase", func(c echo.Context) error {
		return c.JSON(http.StatusOK, schedule.Snapshot())
	})
	g.POST("/testenv/phase", func(c echo.Context) error {
		var req ScheduleRequest
		if err := c.Bind(&req); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		steps, err := req.Steps.parse()
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		schedule.Set(steps)
		return c.JSON(http.StatusOK, schedule.Snapshot())
	})
}
