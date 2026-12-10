package llm

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/BurntSushi/toml"

	"wen/internal/core"
)

// price is CNY per 1k tokens: input / output / cache-hit input.
type price struct {
	input, output, cached float64
}

// builtinPricing is the shipped table (design.md §4.2). It can be
// overridden or extended via ~/.wen/pricing.toml:
//
//	[models.qwen-flash]
//	input = 0.00015
//	output = 0.0015
//	cached = 0.00003
var builtinPricing = map[string]price{
	"qwen-flash":        {0.00015, 0.0015, 0.00003},
	"qwen3-vl-plus":     {0.0008, 0.002, 0.00016},
	"qwen-plus":         {0.0008, 0.002, 0.00016},
	"qwen3-coder-flash": {0.0003, 0.0015, 0.00006},
	// Fireworks deepseek-v4p1-flash: estimate (flash-tier ~$0.3/$1.2 per M
	// tokens at 7.2 CNY/USD); override via ~/.wen/pricing.toml when the
	// exact tariff is known.
	"accounts/fireworks/models/deepseek-v4p1-flash": {0.0022, 0.0086, 0.00044},
}

type pricingOnce struct {
	once  sync.Once
	table map[string]price
}

func (cl *Client) priceTable() map[string]price {
	cl.pricingOnce.once.Do(func() {
		t := make(map[string]price, len(builtinPricing)+4)
		for k, v := range builtinPricing {
			t[k] = v
		}
		if home, err := os.UserHomeDir(); err == nil {
			mergePricingFile(t, filepath.Join(home, ".wen", "pricing.toml"))
		}
		cl.pricingOnce.table = t
	})
	return cl.pricingOnce.table
}

// mergePricingFile overlays a pricing.toml onto t. Missing file or parse
// errors are silent: the builtin table stays in effect. Fields absent from
// a file entry keep their builtin value (if any).
func mergePricingFile(t map[string]price, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var f struct {
		Models map[string]struct {
			Input  *float64 `toml:"input"`
			Output *float64 `toml:"output"`
			Cached *float64 `toml:"cached"`
		} `toml:"models"`
	}
	if _, err := toml.Decode(string(data), &f); err != nil {
		return
	}
	for name, e := range f.Models {
		p := t[name]
		if e.Input != nil {
			p.input = *e.Input
		}
		if e.Output != nil {
			p.output = *e.Output
		}
		if e.Cached != nil {
			p.cached = *e.Cached
		}
		t[name] = p
	}
}

// Cost estimates the round cost in CNY. Cached prompt tokens are billed at
// the cache-hit price. Unknown models return (0, false) so the UI can show
// "—" instead of a misleading zero.
func (cl *Client) Cost(model string, u core.Usage) (float64, bool) {
	p, ok := cl.priceTable()[model]
	if !ok {
		return 0, false
	}
	cached := u.CachedTokens
	if cached < 0 {
		cached = 0
	}
	if cached > u.PromptTokens {
		cached = u.PromptTokens
	}
	full := u.PromptTokens - cached
	cost := float64(full)*p.input/1000 +
		float64(cached)*p.cached/1000 +
		float64(u.CompletionTokens)*p.output/1000
	return cost, true
}
