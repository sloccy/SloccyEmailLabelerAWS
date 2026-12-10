package llm

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/pricing"
)

// Marketplace price entries differ from the ones in pricing.go: the model is identified
// only by its display name (the usage type is generic), prices are usually per 1M tokens,
// global and regional routing are priced separately, and there are no flex SKUs.

// scopedPrice is one model's $/1M price for each routing scope; 0 means unpublished.
type scopedPrice struct {
	regional, global float64
}

// marketplaceCatalog holds marketplace prices keyed by nameKey(model display name).
type marketplaceCatalog struct {
	input, output map[string]scopedPrice
}

// marketplaceUsageRe extracts the SKU kind from a usage type such as
// "USE1-MP:USE1_input_tokens_global_standard-Units".
var marketplaceUsageRe = regexp.MustCompile(`MP:[A-Z0-9]+_(.+)-Units$`)

// marketplaceSKU classifies a usage type. Only plain on-demand token SKUs are accepted:
// batch, cache, long-context, latency-optimized and reserved variants are not.
func marketplaceSKU(usageType string) (direction string, global, ok bool) {
	m := marketplaceUsageRe.FindStringSubmatch(usageType)
	if m == nil {
		return "", false, false
	}
	switch strings.ToLower(m[1]) {
	case "inputtokencount", "input_tokens_standard":
		return directionInput, false, true
	case "inputtokencount_global", "input_tokens_global_standard":
		return directionInput, true, true
	case "outputtokencount", "output_tokens_standard":
		return directionOutput, false, true
	case "outputtokencount_global", "output_tokens_global_standard":
		return directionOutput, true, true
	}
	return "", false, false
}

// pricePer1M returns the entry's on-demand price per 1M tokens, or 0 if it has none in a
// token unit.
func pricePer1M(e priceListEntry) float64 {
	for _, term := range e.Terms.OnDemand {
		for _, dim := range term.PriceDimensions {
			v, err := strconv.ParseFloat(dim.PricePerUnit.USD, 64)
			if err != nil {
				continue
			}
			switch dim.Unit {
			case "1M tokens":
				return v
			case "1K tokens":
				return v * 1000
			}
		}
	}
	return 0
}

var versionPrefixRe = regexp.MustCompile(`\bv(\d)`)

// nameKey normalizes a model display name so that Bedrock's ModelName and the Price
// List's model attribute compare equal: the latter may lead with the provider
// ("OpenAI GPT-5.4" vs "GPT 5.4") and omit a version "v" ("Pegasus 1.2" vs "Pegasus v1.2").
func nameKey(name string) string {
	for _, provider := range []string{"OpenAI ", "TwelveLabs "} {
		name = strings.TrimPrefix(name, provider)
	}
	return normalizeKey(versionPrefixRe.ReplaceAllString(name, "$1"))
}

// add records one price entry, ignoring anything that isn't a plain on-demand token
// price. Where a model has several for the same scope, the lowest wins.
func (mc marketplaceCatalog) add(e priceListEntry) {
	attr := e.Product.Attributes
	direction, global, ok := marketplaceSKU(attr.UsageType)
	if !ok || attr.Feature != "On-demand Inference" || attr.Model == "" {
		return
	}
	price := pricePer1M(e)
	if price <= 0 {
		return
	}
	dst := mc.input
	if direction != directionInput {
		dst = mc.output
	}
	key := nameKey(attr.Model)
	p := dst[key]
	slot := &p.regional
	if global {
		slot = &p.global
	}
	if *slot == 0 || price < *slot {
		*slot = price
	}
	dst[key] = p
}

func newMarketplaceCatalog() marketplaceCatalog {
	return marketplaceCatalog{input: map[string]scopedPrice{}, output: map[string]scopedPrice{}}
}

func fetchMarketplaceCatalog(ctx context.Context, pc *pricing.Client) (marketplaceCatalog, error) {
	mc := newMarketplaceCatalog()
	if err := forEachPriceEntry(ctx, pc, serviceMarketplace, mc.add); err != nil {
		return marketplaceCatalog{}, err
	}
	return mc, nil
}

// prices returns the $/1M input and output prices for a model by display name. Matching
// is exact: a prefix match would price "Claude Opus 4" as "Claude Opus 4.1". The scope
// matching profileRegion is preferred, falling back to the other since some models
// publish only one.
func (mc marketplaceCatalog) prices(modelName, profileRegion string) (in, out float64, ok bool) {
	key := nameKey(modelName)
	pick := func(m map[string]scopedPrice) float64 {
		p := m[key]
		first, second := p.regional, p.global
		if profileRegion == "global" {
			first, second = p.global, p.regional
		}
		switch {
		case first > 0:
			return first
		case second > 0:
			return second
		}
		return CostUnknown
	}
	in, out = pick(mc.input), pick(mc.output)
	return in, out, in != CostUnknown
}
