package llm

import (
	"encoding/json"
	"fmt"
	"testing"
)

func marketplaceEntry(t *testing.T, model, usageType, unit, usd string) priceListEntry {
	t.Helper()
	raw := fmt.Sprintf(`{"product":{"attributes":{"model":%q,"usagetype":%q,"feature":"On-demand Inference"}},
		"terms":{"OnDemand":{"t":{"priceDimensions":{"d":{"unit":%q,"pricePerUnit":{"USD":%q}}}}}}}`, model, usageType, unit, usd)
	var e priceListEntry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestMarketplaceCatalog(t *testing.T) {
	mc := newMarketplaceCatalog()
	for _, r := range []struct{ model, usage, unit, usd string }{
		{"Claude Sonnet 4.6", "USE1-MP:USE1_InputTokenCount-Units", "1M tokens", "3.3"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_InputTokenCount_Global-Units", "1M tokens", "3.0"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_OutputTokenCount-Units", "1M tokens", "16.5"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_OutputTokenCount_Global-Units", "1M tokens", "15"},
		// Variants that must be ignored, all cheaper than the real price.
		{"Claude Sonnet 4.6", "USE1-MP:USE1_InputTokenCount_Batch-Units", "1M tokens", "1"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_CacheReadInputTokenCount-Units", "1M tokens", "0.3"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_input_tokens_long_ctx_standard-Units", "1M tokens", "1"},
		{"Claude Sonnet 4.6", "USE1-MP:USE1_InputTokenCount-Units", "hour", "0.1"},
		{"OpenAI GPT-5.4", "USE1-MP:USE1_input_tokens_standard-Units", "1M tokens", "2.75"},
		{"Claude Opus 4.1", "USE1-MP:USE1_InputTokenCount-Units", "1K tokens", "0.015"},
	} {
		mc.add(marketplaceEntry(t, r.model, r.usage, r.unit, r.usd))
	}

	cases := []struct {
		name, region string
		in, out      float64
		ok           bool
	}{
		{"Claude Sonnet 4.6", "global", 3.0, 15, true},
		{"Claude Sonnet 4.6", "us", 3.3, 16.5, true},
		{"Claude Sonnet 4.6", "", 3.3, 16.5, true},
		{"GPT 5.4", "global", 2.75, CostUnknown, true}, // only a regional price exists
		{"Claude Opus 4.1", "us", 15, CostUnknown, true},
		{"Claude Opus 4", "us", CostUnknown, CostUnknown, false}, // no prefix matching
		{"", "us", CostUnknown, CostUnknown, false},
	}
	for _, c := range cases {
		in, out, ok := mc.prices(c.name, c.region)
		if in != c.in || out != c.out || ok != c.ok {
			t.Errorf("prices(%q, %q) = (%v, %v, %v), want (%v, %v, %v)", c.name, c.region, in, out, ok, c.in, c.out, c.ok)
		}
	}
}

func TestNameKey(t *testing.T) {
	for _, c := range [][2]string{
		{"OpenAI GPT-5.4", "GPT 5.4"},
		{"TwelveLabs Pegasus 1.5", "Pegasus v1.5"},
		{"Pegasus 1.2", "Pegasus v1.2"},
	} {
		if nameKey(c[0]) != nameKey(c[1]) {
			t.Errorf("nameKey(%q) = %q, nameKey(%q) = %q, want equal", c[0], nameKey(c[0]), c[1], nameKey(c[1]))
		}
	}
}

// TestPriceListNamingGaps covers usage types whose naming differs from the Bedrock model id.
func TestPriceListNamingGaps(t *testing.T) {
	cases := []struct{ usageType, modelID string }{
		{"USE1-Nova2.0Lite-input-tokens", "amazon.nova-2-lite-v1:0"},
		{"USE1-MistralLarge-input-tokens", "mistral.mistral-large-2402-v1:0"},
		{"USE1-MistralSmall-input-tokens", "mistral.mistral-small-2402-v1:0"},
		{"USE1-PixtralLarge2502-input-tokens", "mistral.pixtral-large-2502-v1:0"},
		{"USE1-NovaSonic2.5-text-input-tokens", "amazon.nova-2-5-sonic"},
		{"USE1-mistral.magistral-small-2509-mantle-input-tokens-standard", "mistral.magistral-small-2509"},
	}
	for _, c := range cases {
		base, _, _, ok := bedrockPriceBaseID(c.usageType)
		if !ok {
			t.Errorf("bedrockPriceBaseID(%q) rejected", c.usageType)
			continue
		}
		cat := map[string]bool{}
		for _, k := range candidateKeys(base) {
			cat[k] = true
		}
		if _, found := lookup(cat, c.modelID); !found {
			t.Errorf("%q does not resolve from %q", c.modelID, c.usageType)
		}
	}
}
