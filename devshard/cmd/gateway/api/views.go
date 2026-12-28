package api

import (
	"slices"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/gatewayprotocol/chatframe"
	"devshard/types"
)

type modelListResponse struct {
	Object string            `json:"object"`
	Data   []modelDescriptor `json:"data"`
}

type modelDescriptor struct {
	ID                  string            `json:"id"`
	Object              string            `json:"object"`
	Created             int64             `json:"created"`
	OwnedBy             string            `json:"owned_by"`
	Name                string            `json:"name"`
	ContextLength       uint64            `json:"context_length,omitempty"`
	MaxCompletionTokens uint64            `json:"max_completion_tokens,omitempty"`
	Architecture        modelArchitecture `json:"architecture"`
	Pricing             modelPricing      `json:"pricing"`
	TopProvider         modelTopProvider  `json:"top_provider"`
}

type modelArchitecture struct {
	Modality         string   `json:"modality"`
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
	Tokenizer        string   `json:"tokenizer,omitempty"`
	InstructType     string   `json:"instruct_type,omitempty"`
}

type modelPricing struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
	Request    string `json:"request"`
}

type modelTopProvider struct {
	ContextLength       uint64 `json:"context_length,omitempty"`
	MaxCompletionTokens uint64 `json:"max_completion_tokens,omitempty"`
	IsModerated         bool   `json:"is_moderated"`
}

// filterOptions expresses forcing as its opposite, so an Options built without it keeps forcing; the model-dependent knobs are read from the model's own configuration.
func filterOptions(configuration *config.Config, admin bool, stopTokenVocabulary func(model string) int, profiles *filters.ProfileSet) filters.Options {
	return filters.Options{
		Profiles:            profiles,
		Admin:               admin,
		KeepClientStream:    func(model string) bool { return !configuration.For(model).Limits.ForceUpstreamStreaming },
		DefaultMaxTokens:    uint64(configuration.Limits.DefaultMaxTokens),
		MaxTokensCap:        uint64(configuration.Limits.MaxTokensCap),
		ModelTokenLimits:    modelTokenLimits(configuration),
		StopTokenVocabulary: stopTokenVocabulary,
	}
}

type participantLists struct {
	Trust       []string `json:"trust"`
	Shadow      []string `json:"shadow"`
	Unthrottled []string `json:"unthrottled"`
}

type participantsInForce struct {
	Network participantLists            `json:"network"`
	Models  map[string]participantLists `json:"models"`
}

func participantViews(configuration *config.Config) participantsInForce {
	view := participantsInForce{Network: listsOf(configuration.Scheduler.Participants), Models: map[string]participantLists{}}
	for _, model := range configuration.ModelNames() {
		view.Models[model] = listsOf(configuration.For(model).Scheduler.Participants)
	}
	return view
}

func listsOf(participants config.Participants) participantLists {
	return participantLists{
		Trust:       append([]string{}, participants.Trust...),
		Shadow:      append([]string{}, participants.Shadow...),
		Unthrottled: append([]string{}, participants.Unthrottled...),
	}
}

func modelTokenLimits(configuration *config.Config) func(string) (uint64, uint64) {
	if !configuration.HasModels() {
		return nil
	}
	return func(model string) (uint64, uint64) {
		limits := configuration.For(model).Limits
		return uint64(limits.DefaultMaxTokens), uint64(limits.MaxTokensCap)
	}
}

func (s *Server) modelList(models []string) modelListResponse {
	configuration := s.config.Load()
	created := s.now().Unix()
	data := make([]modelDescriptor, 0, len(models))
	for _, model := range models {
		tokenCap := uint64(max(configuration.For(model).Limits.MaxTokensCap, 0))
		data = append(data, modelDescriptor{
			ID:                  model,
			Object:              "model",
			Created:             created,
			OwnedBy:             "gonka",
			Name:                model,
			ContextLength:       tokenCap,
			MaxCompletionTokens: tokenCap,
			Architecture: modelArchitecture{
				Modality:         "text->text",
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
				Tokenizer:        "Other",
			},
			Pricing:     modelPricing{Prompt: "0", Completion: "0", Request: "0"},
			TopProvider: modelTopProvider{ContextLength: tokenCap, MaxCompletionTokens: tokenCap},
		})
	}
	return modelListResponse{Object: "list", Data: data}
}

type statusResponse struct {
	Mode            string            `json:"mode"`
	PoCMode         string            `json:"poc_mode"`
	Version         string            `json:"version"`
	RequestsBlocked bool              `json:"requests_blocked"`
	BlockReason     chain.BlockReason `json:"block_reason,omitempty"`
	ChainPhase      chain.EpochPhase  `json:"chain_phase,omitempty"`
	Models          []string          `json:"models"`
	Devshards       []devshardStatus  `json:"devshards"`
	Limiter         limiterStatus     `json:"limiter"`
	Capacity        []capacityStatus  `json:"capacity"`
}

// The two views below keep the storage rows out of the response: a column rename would change the API.
type devshardView struct {
	EscrowID          string               `json:"id"`
	PrivateKeyEnv     string               `json:"private_key_env"`
	Model             string               `json:"model"`
	Active            bool                 `json:"active"`
	RotationRole      string               `json:"rotation_role"`
	RotationEpoch     int64                `json:"rotation_epoch"`
	ChainEpoch        uint64               `json:"chain_epoch"`
	Amount            uint64               `json:"amount"`
	GoneFromChain     bool                 `json:"gone_from_chain"`
	SettlementPending bool                 `json:"settlement_pending"`
	SettleTxHash      string               `json:"settle_tx_hash,omitempty"`
	RoutePrefix       string               `json:"route_prefix,omitempty"`
	Runtime           *devshardRuntimeView `json:"runtime,omitempty"`
}

type devshardRuntimeView struct {
	Nonce uint64 `json:"nonce"`
}

type rotationView struct {
	Model       string    `json:"model_id"`
	Role        string    `json:"role"`
	Stage       string    `json:"stage"`
	Epoch       uint64    `json:"epoch"`
	Completed   bool      `json:"completed"`
	CreateError string    `json:"create_error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func devshardViews(records []store.DevshardRecord) []devshardView {
	views := make([]devshardView, 0, len(records))
	for _, record := range records {
		views = append(views, devshardView{
			EscrowID:          record.EscrowID,
			PrivateKeyEnv:     record.PrivateKeyEnv,
			Model:             record.Model,
			Active:            record.Active,
			RotationRole:      string(record.RotationRole),
			RotationEpoch:     record.RotationEpoch,
			ChainEpoch:        record.ChainEpoch,
			Amount:            record.Amount,
			GoneFromChain:     record.GoneFromChain,
			SettlementPending: record.SettlementPending,
			SettleTxHash:      record.SettleTxHash,
			RoutePrefix:       record.RoutePrefix,
		})
	}
	return views
}

func rotationViews(statuses []store.RotationStatus) []rotationView {
	views := make([]rotationView, 0, len(statuses))
	for _, status := range statuses {
		views = append(views, rotationView{
			Model:       status.Model,
			Role:        string(status.Role),
			Stage:       status.Stage,
			Epoch:       status.Epoch,
			Completed:   status.Completed,
			CreateError: status.CreateError,
			UpdatedAt:   status.UpdatedAt,
		})
	}
	return views
}

// SessionVersion is the protocol tag an escrow is bound to. See README.md, "The views a response is built from".
type devshardStatus struct {
	EscrowID       string               `json:"id"`
	Model          string               `json:"model"`
	ActiveRequests int                  `json:"active_requests"`
	Nonce          uint64               `json:"nonce"`
	Phase          string               `json:"phase"`
	Balance        uint64               `json:"balance,omitempty"`
	SessionVersion string               `json:"session_version,omitempty"`
	Config         *statusSessionConfig `json:"config,omitempty"`
}

type statusSessionConfig struct {
	RefusalTimeout            int64  `json:"refusal_timeout"`
	ExecutionTimeout          int64  `json:"execution_timeout"`
	TokenPrice                uint64 `json:"token_price"`
	CreateDevshardFee         uint64 `json:"create_devshard_fee"`
	FeePerNonce               uint64 `json:"fee_per_nonce"`
	VoteThreshold             uint32 `json:"vote_threshold"`
	ValidationRate            uint32 `json:"validation_rate"`
	InferenceSealGraceNonces  uint32 `json:"inference_seal_grace_nonces"`
	InferenceSealGraceSeconds uint32 `json:"inference_seal_grace_seconds"`
	AutoSealEveryNNonces      uint32 `json:"auto_seal_every_n_nonces"`
	HeightsyncTimeoutClock    bool   `json:"heightsync_timeout_clock"`
	ChatFrameJoin             uint32 `json:"chat_frame_join"`
	ChatFrameSignEvery        uint32 `json:"chat_frame_sign_every"`
}

type sessionConfigReader interface {
	SessionConfig() types.SessionConfig
}

func sessionConfigView(session registry.EscrowSession) *statusSessionConfig {
	reader, readable := session.(sessionConfigReader)
	if !readable {
		return nil
	}
	frozen := reader.SessionConfig()
	chatFrames := chatframe.Schedule(frozen.ChatFrameJoin, frozen.ChatFrameSignEvery)
	return &statusSessionConfig{
		RefusalTimeout:            frozen.RefusalTimeout,
		ExecutionTimeout:          frozen.ExecutionTimeout,
		TokenPrice:                frozen.TokenPrice,
		CreateDevshardFee:         frozen.CreateDevshardFee,
		FeePerNonce:               frozen.FeePerNonce,
		VoteThreshold:             frozen.VoteThreshold,
		ValidationRate:            frozen.ValidationRate,
		InferenceSealGraceNonces:  frozen.InferenceSealGraceNonces,
		InferenceSealGraceSeconds: frozen.InferenceSealGraceSeconds,
		AutoSealEveryNNonces:      frozen.AutoSealEveryNNonces,
		HeightsyncTimeoutClock:    frozen.HeightsyncTimeoutClock,
		ChatFrameJoin:             chatFrames.Join,
		ChatFrameSignEvery:        chatFrames.SignEvery,
	}
}

type limiterStatus struct {
	MaxConcurrentRequests  int64 `json:"max_concurrent_requests"`
	MaxInputTokensInFlight int64 `json:"max_input_tokens_in_flight"`
	DefaultMaxTokens       int64 `json:"default_max_tokens"`
	MaxTokensCap           int64 `json:"max_tokens_cap"`
}

// capacityStatus carries each weight under both spellings. See observability.md, "Reading the gateway's state".
type capacityStatus struct {
	Model                      string  `json:"model"`
	CurrentWeight              float64 `json:"current_weight"`
	TotalWeight                float64 `json:"total_weight"`
	BaselineWeight             float64 `json:"baseline_weight"`
	FullWeight                 float64 `json:"full_weight"`
	ScaleFactor                float64 `json:"scale_factor"`
	LimitShare                 float64 `json:"limit_share"`
	InputTokensPer10000Weight  float64 `json:"input_tokens_per_10000_weight"`
	OutputTokensPer10000Weight float64 `json:"output_tokens_per_10000_weight"`
}

func (s *Server) status(escrows []scheduler.Escrow) statusResponse {
	configuration := s.config.Load()
	snapshot := s.snapshots.Snapshot()
	models := make([]string, 0, len(escrows))
	devshards := make([]devshardStatus, 0, len(escrows))
	for _, escrow := range escrows {
		if !slices.Contains(models, escrow.Model) {
			models = append(models, escrow.Model)
		}
		devshards = append(devshards, s.devshardStatus(escrow))
	}
	capacity := make([]capacityStatus, 0, len(models))
	for _, model := range models {
		modelCapacity := s.capacity.ForModel(model)
		capacity = append(capacity, capacityStatus{
			Model:                      model,
			CurrentWeight:              modelCapacity.CurrentWeight,
			TotalWeight:                modelCapacity.CurrentWeight,
			BaselineWeight:             modelCapacity.BaselineWeight,
			FullWeight:                 modelCapacity.BaselineWeight,
			ScaleFactor:                modelCapacity.ScaleFactor,
			LimitShare:                 modelCapacity.ScaleFactor,
			InputTokensPer10000Weight:  modelCapacity.InputTokensPer10000Weight,
			OutputTokensPer10000Weight: modelCapacity.OutputTokensPer10000Weight,
		})
	}
	refusal := admission(snapshot, configuration.Modes, s.now(), configuration.Chain.SnapshotMaxAgeSeconds)
	return statusResponse{
		Mode:            statusMode,
		PoCMode:         configuration.Modes.PoCMode,
		Version:         s.version,
		RequestsBlocked: refusal != nil,
		BlockReason:     statusBlockReason(snapshot, refusal),
		ChainPhase:      snapshot.EpochPhase,
		Models:          models,
		Devshards:       devshards,
		Limiter: limiterStatus{
			MaxConcurrentRequests:  configuration.Limits.Concurrency.MaxRequests,
			MaxInputTokensInFlight: configuration.Limits.MaxInputTokensInFlight,
			DefaultMaxTokens:       configuration.Limits.DefaultMaxTokens,
			MaxTokensCap:           configuration.Limits.MaxTokensCap,
		},
		Capacity: capacity,
	}
}

func (s *Server) devshardStatus(escrow scheduler.Escrow) devshardStatus {
	status := devshardStatus{EscrowID: escrow.ID, Model: escrow.Model, ActiveRequests: escrow.ActiveUsers}
	session, held := s.escrows.RoutableSession(escrow.ID)
	if !held {
		return status
	}
	status.Nonce = session.PublishedNonce()
	status.Phase = phaseName(session.Phase())
	status.Balance = session.Balance()
	status.SessionVersion = session.ProtocolVersion()
	status.Config = sessionConfigView(session)
	return status
}

func phaseName(phase types.SessionPhase) string {
	switch phase {
	case types.PhaseActive:
		return phaseNameActive
	case types.PhaseFinalizing:
		return phaseNameFinalizing
	case types.PhaseSettlement:
		return phaseNameSettlement
	}
	return phaseNameUnknown
}

// statusBlockReason names why the shard is refusing. See README.md, "Errors and statuses".
func statusBlockReason(snapshot chain.PhaseSnapshot, refusal error) chain.BlockReason {
	if chainUnreadable(refusal) {
		return chain.BlockReasonSnapshotStale
	}
	return snapshot.BlockReason
}
