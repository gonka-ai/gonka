package types

import "testing"

func TestMaxModelLen_ParsesArgs(t *testing.T) {
	n, ok := MaxModelLen([]string{"--dtype", "bfloat16", "--max-model-len", "131072"})
	if !ok || n != 131072 {
		t.Fatalf("flag pair: got %d %v", n, ok)
	}
	n, ok = MaxModelLen([]string{"--max-model-len=4096", "--dtype", "float16"})
	if !ok || n != 4096 {
		t.Fatalf("equals form: got %d %v", n, ok)
	}
	if _, ok := MaxModelLen([]string{"--max-model-len"}); ok {
		t.Fatal("missing value parsed")
	}
	if _, ok := MaxModelLen([]string{"--max-model-len", "0"}); ok {
		t.Fatal("zero parsed")
	}
	if _, ok := MaxModelLen([]string{"--dtype", "bfloat16"}); ok {
		t.Fatal("absent flag parsed")
	}
}

func TestMaxModelLen_LastFlagWins(t *testing.T) {
	n, ok := MaxModelLen([]string{"--max-model-len", "1000", "--max-model-len", "9"})
	if !ok || n != 9 {
		t.Fatalf("last pair: got %d %v", n, ok)
	}
	n, ok = MaxModelLen([]string{"--max-model-len=nope", "--max-model-len", "4096"})
	if !ok || n != 4096 {
		t.Fatalf("good flag after a bad one: got %d %v", n, ok)
	}
	if _, ok := MaxModelLen([]string{"--max-model-len", "4096", "--max-model-len=0"}); ok {
		t.Fatal("bad last flag kept the earlier value")
	}
	if _, ok := MaxModelLen([]string{"--max-model-len", "4096", "--max-model-len"}); ok {
		t.Fatal("trailing flag with no value parsed")
	}
}

func TestInputSpreadFor_KnownModels(t *testing.T) {
	n, ok := InputSpreadFor(DeepSeekV4FlashModelID)
	if !ok || n != 96 {
		t.Fatalf("deepseek: %d %v", n, ok)
	}
	n, ok = InputSpreadFor(MiniMaxM27ModelID)
	if !ok || n != 8 {
		t.Fatalf("minimax: %d %v", n, ok)
	}
	n, ok = InputSpreadFor(GLM53FlashModelID)
	if !ok || n != 8 {
		t.Fatalf("glm: %d %v", n, ok)
	}
	if _, ok := InputSpreadFor("llama"); ok {
		t.Fatal("unknown model has a spread")
	}
	if MaxTabulatedInputSpread() != 96 {
		t.Fatalf("max spread %d", MaxTabulatedInputSpread())
	}
}

func TestChainContextLimits_CachesPerEpochModel(t *testing.T) {
	var cache ModelLenCache
	first, ok := cache.Limit(7, "llama", []string{"--max-model-len", "1000"})
	if !ok || first != 1000 {
		t.Fatalf("first: %d %v", first, ok)
	}
	second, ok := cache.Limit(7, "llama", []string{"--max-model-len", "9"})
	if !ok || second != 1000 {
		t.Fatalf("cached: %d %v", second, ok)
	}
	other, ok := cache.Limit(8, "llama", []string{"--max-model-len", "9"})
	if !ok || other != 9 {
		t.Fatalf("other epoch: %d %v", other, ok)
	}
	model, ok := cache.Limit(7, "other", []string{"--max-model-len", "3"})
	if !ok || model != 3 {
		t.Fatalf("other model: %d %v", model, ok)
	}
	if _, ok := cache.Limit(1, "missing", nil); ok {
		t.Fatal("unknown args cached")
	}
}
