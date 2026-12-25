// Run from inference-chain with go run ../proposals/max-weight-from-model/sim.go
package main

import (
	"fmt"
	"math/rand"

	coeff "github.com/productscience/inference/x/inference/coefficients"
	"github.com/productscience/inference/x/inference/types"
)

func main() {
	fmt.Println("difficulty cap_bps freeze epoch flexible_on_light extra_on_light capped compute% weight% light_base_coeff")
	for _, difficulty := range []float64{0.05, 0.1, 0.2} {
		for _, limit := range []int64{0, 800, 1500, 2500} {
			run(difficulty, limit, false)
		}
	}
	run(0.1, 800, true)
}

func run(difficulty float64, limit int64, freeze bool) {
	d := types.DecimalFromFloat
	params := &types.DynamicCoefficientParams{TargetZoneBps: 500, StepMin: d(.005), StepMax: d(.05), BootstrapStepMax: d(.25), BootstrapShareBps: 100}
	models := []*types.ConfirmationWeightScale{
		{ModelId: "base", Config: &types.DynamicCoefficientModelConfig{CoeffMin: d(1), CoeffMax: d(1), RelativeDifficulty: d(1), TargetShareBps: 8500}},
		{ModelId: "light", Config: &types.DynamicCoefficientModelConfig{CoeffMin: d(.05), CoeffMax: d(.2), RelativeDifficulty: d(difficulty), TargetShareBps: 1500}},
	}
	ids := []string{"base", "light"}
	rng := rand.New(rand.NewSource(1))
	const unit int64 = 10000
	var light [200]bool
	var prior []*types.ConfirmationWeightScale
	var previous map[string]int64
	var bound bool
	var external int64
	for epoch := 1; epoch <= 150; epoch++ {
		transition, err := coeff.Calculate(params, models, prior, previous, nil, ids, prior != nil)
		if err != nil {
			panic(err)
		}
		state := transition.Scales
		// Sensitivity run only: retain the prior base, step and sign on an upward adjustment.
		if freeze && bound && base(state) > base(prior) {
			state = prior
		}

		// Extra GPUs can only run the light model.
		switch epoch {
		case 101:
			external = 2000 * 10 * unit
		case 121:
			external = 0
		}
		raw := map[string]int64{"base": 0, "light": external}
		speed := func(i int) int64 { return int64(8+4*(i%2)) * unit }
		move := func(i int, direction int64) {
			raw["base"] -= direction * unit
			raw["light"] += direction * speed(i)
		}
		for i, on := range light {
			raw["base"] += unit
			if on {
				move(i, 1)
			}
		}
		weight := func() (int64, bool) {
			e, err := coeff.EffectiveForAllocation(params, state, raw, ids)
			if err != nil {
				panic(err)
			}
			w := e["light"].MulInt64(raw["light"]).TruncateInt64()
			if limit > 0 && limit < 10000 {
				budget := raw["base"] * limit / (10000 - limit)
				if w > budget {
					return budget, true
				}
			}
			return w, false
		}
		// Evaluate the light option with this GPU on it. Base always earns unit.
		for pass := 0; ; pass++ {
			if pass == 100 {
				panic("allocation did not settle")
			}
			changed := false
			for _, i := range rng.Perm(len(light)) {
				if !light[i] {
					move(i, 1)
				}
				w, _ := weight()
				credit := float64(w*speed(i)) / float64(raw["light"])
				stay := credit > 1.01*float64(unit) || (light[i] && credit*1.01 >= float64(unit))
				if !stay {
					move(i, -1)
				}
				changed = changed || stay != light[i]
				light[i] = stay
			}
			if !changed {
				break
			}
		}
		w, capped := weight()
		total := w + raw["base"]
		if total <= 0 || (limit > 0 && w*10000 > limit*total) {
			panic("invalid weight share")
		}
		if epoch == 100 || epoch == 101 || epoch == 120 || epoch == 121 || epoch == 150 {
			norm := difficulty * float64(raw["light"])
			fmt.Printf("%.2f %4d %5t %3d %3d %4d %5t %6.2f %6.2f %.5f\n",
				difficulty, limit, freeze, epoch, 200-raw["base"]/unit, external/(10*unit), capped,
				100*norm/(norm+float64(raw["base"])), 100*float64(w)/float64(total), base(state))
		}
		prior, previous, bound = state, raw, capped
	}
}

func base(state []*types.ConfirmationWeightScale) float64 {
	v, err := state[1].BaseCoefficient.ToLegacyDec()
	if err != nil {
		panic(err)
	}
	return v.MustFloat64()
}
