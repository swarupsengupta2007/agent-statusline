package claude

import (
	"math"
	"testing"
)

func TestPriceForModel55AndPrefixes(t *testing.T) {
	cases := []struct {
		model     string
		in        float64
		out       float64
		cacheRead float64
		known     bool
	}{
		{"claude-opus-5-5", 4.00, 20.00, 0.20, true},
		{"azure_ai/claude-opus-5-5", 4.00, 20.00, 0.20, true},
		{"bedrock/global.anthropic.claude-opus-5-5-20261001-v1:0", 4.00, 20.00, 0.20, true},
		{"claude-opus-5", 5.00, 25.00, 0.50, true},
		{"claude-sonnet-5-5", 2.00, 10.00, 0.20, true},
		{"claude-sonnet-5", 2.00, 10.00, 0.20, true},
		{"anthropic.claude-sonnet-5-20270101", 2.00, 10.00, 0.20, true},
		{"claude-sonnet-4-6", 3.00, 15.00, 0.30, true},
		{"claude-haiku-5-5", 0.10, 0.50, 0.01, true},
		{"azure_ai/claude-haiku-5-5", 0.10, 0.50, 0.01, true},
		{"bedrock/global.anthropic.claude-haiku-5-5-20261001-v1:0", 0.10, 0.50, 0.01, true},
		{"claude-haiku-4-5", 1.00, 5.00, 0.10, true},
		{"claude-fable-5-1", 10.00, 50.00, 0.25, true},
		{"claude-mythos-5-1", 10.00, 50.00, 0.25, true},
		{"claude-fable-5", 10.00, 50.00, 1.00, true},
		{"claude-mystery-9", defaultPriceIn, defaultPriceOut, defaultPriceIn * cacheReadMult, false},
	}
	for _, tc := range cases {
		p, known := priceForModel(tc.model, 0)
		if known != tc.known ||
			math.Abs(p.in-tc.in) > 1e-9 ||
			math.Abs(p.out-tc.out) > 1e-9 ||
			math.Abs(p.cacheReadRate()-tc.cacheRead) > 1e-9 {
			t.Errorf("%q: got (%+v cr=%.4f known=%v), want (in=%.2f out=%.2f cr=%.4f known=%v)",
				tc.model, p, p.cacheReadRate(), known, tc.in, tc.out, tc.cacheRead, tc.known)
		}
	}
}

func TestEstimateEntryUSD(t *testing.T) {
	// Opus 5.5: $4 in, $0.20 cache read, $5 5m write, $8 1h write, $20 out
	usd, tokens, known := estimateEntryUSD(map[string]any{
		"input_tokens":                float64(1000),
		"output_tokens":               float64(500),
		"cache_read_input_tokens":     float64(20000),
		"cache_creation_input_tokens": float64(300),
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": float64(100),
			"ephemeral_1h_input_tokens": float64(200),
		},
	}, "azure_ai/claude-opus-5-5", 0)
	// (1000*4 + 20000*0.20 + 100*5 + 200*8 + 500*20) / 1e6 = 20100 / 1e6 = 0.0201
	if !known || tokens != 21800 || math.Abs(usd-0.0201) > 1e-9 {
		t.Fatalf("opus-5-5: got usd=%.9f tokens=%d known=%v, want 0.0201 21800 true", usd, tokens, known)
	}

	// Haiku 5.5: $0.10 in, $0.01 cache read, $0.125 5m write, $0.50 out
	usd, tokens, known = estimateEntryUSD(map[string]any{
		"input_tokens":                float64(100000),
		"output_tokens":               float64(10000),
		"cache_read_input_tokens":     float64(1000000),
		"cache_creation_input_tokens": float64(40000),
		"cache_creation":              map[string]any{}, // empty breakdown still counts cache_creation_input_tokens
	}, "bedrock/global.anthropic.claude-haiku-5-5", 0)
	// (100k*0.10 + 1M*0.01 + 40k*0.125 + 10k*0.50) / 1e6 = (10000 + 10000 + 5000 + 5000) / 1e6 = 0.03
	if !known || tokens != 1150000 || math.Abs(usd-0.03) > 1e-9 {
		t.Fatalf("haiku-5-5: got usd=%.9f tokens=%d known=%v, want 0.03 1150000 true", usd, tokens, known)
	}
}
