package video

// limits are the plugin's bounds for a check: difference, rounding and chain at most, novelty and part at least.
type limits struct {
	Difference float64 `json:"difference"`
	Rounding   float64 `json:"rounding"`
	Novelty    float64 `json:"novelty"`
	Part       float64 `json:"part"`
	Chain      float64 `json:"chain"`
}

// modelLimits is keyed by the model's id on the chain. The values are the plugin's own for these models. All hosts must judge alike, so no setting changes them. A model without an entry is served but not checked.
var modelLimits = map[string]limits{
	"Wan-AI/Wan2.2-T2V-A14B-Diffusers": {Difference: 0.05, Rounding: 1.2, Novelty: 0.7, Part: 0.6, Chain: 0.02},
	"MiniMaxAI/MiniMax-H3":             {Difference: 0.10, Rounding: 1.5, Novelty: 0.7, Part: 0.6, Chain: 0.02},
}
