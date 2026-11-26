package types

import (
	"strconv"
	"strings"
	"sync"
)

// MaxModelLen reads --max-model-len from governance model args. vLLM uses the
// last occurrence. A missing flag, a trailing flag with no value, or a last
// value that is not a positive integer is unknown.
func MaxModelLen(args []string) (uint64, bool) {
	var limit uint64
	ok := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var value string
		switch {
		case arg == "--max-model-len":
			if i+1 >= len(args) {
				return 0, false
			}
			i++
			value = args[i]
		case strings.HasPrefix(arg, "--max-model-len="):
			value = strings.TrimPrefix(arg, "--max-model-len=")
		default:
			continue
		}
		n, parsed := parseModelLen(strings.TrimSpace(value))
		if !parsed {
			limit = 0
			ok = false
			continue
		}
		limit = n
		ok = true
	}
	return limit, ok
}

func parseModelLen(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

type modelLenKey struct {
	epoch uint64
	model string
}

// ModelLenCache keeps one governance limit per (epoch, model). The first
// parsed value wins. A later call with different args does not replace it.
type ModelLenCache struct {
	mu sync.Mutex
	m  map[modelLenKey]uint64
}

// Limit returns the cached limit, or parses args and stores that parse.
// Unknown args leave the cache unchanged.
func (c *ModelLenCache) Limit(epoch uint64, model string, args []string) (uint64, bool) {
	if c == nil {
		return MaxModelLen(args)
	}
	key := modelLenKey{epoch: epoch, model: model}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[modelLenKey]uint64)
	}
	if n, ok := c.m[key]; ok {
		return n, true
	}
	n, ok := MaxModelLen(args)
	if !ok {
		return 0, false
	}
	c.m[key] = n
	return n, true
}
