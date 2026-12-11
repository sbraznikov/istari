package codex

import "github.com/sbraznikov/istari/internal/harness"

// price is in dollars per million tokens.
type price struct{ input, output, cached, written float64 }

// prices are the published API rates on 2026-12-11:
// https://developers.openai.com/api/docs/models/gpt-6.1-sol
var prices = map[string]price{
	"gpt-6.1-sol": {input: 2, output: 10, cached: .10, written: 2.50},
}

// usage estimates cost under spec section 7.5. Input includes cache hits;
// output already includes reasoning. A missing model uses the highest rates.
func (u tokenUsage) usage(model string) harness.Usage {
	p, ok := prices[model]
	if !ok {
		for _, candidate := range prices {
			p = price{input: max(p.input, candidate.input), output: max(p.output, candidate.output), cached: max(p.cached, candidate.cached), written: max(p.written, candidate.written)}
		}
	}
	r := harness.Usage{InputTokens: max(0, u.Input-u.Cached-u.Written), CacheReadTokens: u.Cached, CacheWriteTokens: u.Written, OutputTokens: u.Output}
	r.CostUSD = (float64(r.InputTokens)*p.input + float64(r.OutputTokens)*p.output + float64(r.CacheReadTokens)*p.cached + float64(r.CacheWriteTokens)*p.written) / 1e6
	return r
}
