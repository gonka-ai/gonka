package validation

import "math"

const (
	philoxM0 = 0xD2511F53
	philoxM1 = 0xCD9E8D57
	philoxW0 = 0x9E3779B9
	philoxW1 = 0xBB67AE85
)

func philox4x32x10(c0, c1, c2, c3, k0, k1 uint32) [4]uint32 {
	for round := 0; round < 10; round++ {
		p0 := uint64(philoxM0) * uint64(c0)
		p1 := uint64(philoxM1) * uint64(c2)
		c0, c1, c2, c3 = uint32(p1>>32)^c1^k0, uint32(p1), uint32(p0>>32)^c3^k1, uint32(p0)
		k0 += philoxW0
		k1 += philoxW1
	}
	return [4]uint32{c0, c1, c2, c3}
}

// TorchExponential approximates torch.Tensor.exponential_ on CUDA for a seeded request.
// The sampler launches one Philox4x32-10 kernel per decoding step.
// With an uncapped grid, token i uses the first word from thread i at any row width.
// See devshard/docs/proposals/tape-validation.md for the capped-grid layout.
func TorchExponential(seed uint64, step uint32, token int) float64 {
	words := philox4x32x10(step, 0, uint32(token), 0, uint32(seed), uint32(seed>>32))
	// Keep the float32 rounding steps separate for curand_uniform's (0, 1] range.
	u := float32(float32(words[0])*float32(2.3283064365386963e-10)) + float32(1.1641532182693481e-10)
	const eps = float32(5.960464477539063e-08)
	if u >= 1-eps/2 {
		return float64(eps / 2)
	}
	return -math.Log(float64(u))
}

// TapeNoise converts the exponential draw q to the Gumbel noise that vLLM
// adds to the token's log probability when it ranks candidates by p/q.
func TapeNoise(seed uint64, step uint32, token int) float64 {
	return -math.Log(TorchExponential(seed, step, token))
}
