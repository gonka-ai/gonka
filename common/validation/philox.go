package validation

import "math"

// This CUDA layout assigns one thread to each token. A capped grid can reuse threads.
// See devshard/docs/proposals/tape-validation.md for the GPU limits.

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

// TorchExponential reproduces the seeded PyTorch CUDA exponential draw for one token.
func TorchExponential(seed uint64, step uint32, token int) float64 {
	words := philox4x32x10(step, 0, uint32(token), 0, uint32(seed), uint32(seed>>32))
	// Keep the float32 rounding steps separate to match curand_uniform.
	u := float32(float32(words[0])*float32(2.3283064365386963e-10)) + float32(1.1641532182693481e-10)
	const eps = float32(5.960464477539063e-08)
	if u >= 1-eps/2 {
		return float64(eps / 2)
	}
	return -math.Log(float64(u))
}

// TapeNoise returns the Gumbel noise for one token at a decoding step.
func TapeNoise(seed uint64, step uint32, token int) float64 {
	return -math.Log(TorchExponential(seed, step, token))
}
