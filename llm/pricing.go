package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	pricingtypes "github.com/aws/aws-sdk-go-v2/service/pricing/types"
)

// CostUnknown is the sentinel InputCostPer1M for models with no known price.
// It sorts last in the model dropdown.
const CostUnknown = -1.0

// directionInput and directionOutput are the two token price directions.
const (
	directionInput  = "input"
	directionOutput = "output"
)

// pricingRegion is where the AWS Price List API is queried. It's a single global
// catalog (the API itself only runs in us-east-1/ap-south-1, regardless of which
// regions the priced models actually run in) — so this has no bearing on the geo
// policy applied elsewhere (see ListAvailableModels, ModelOption.ProfileRegion, and
// classifyModelAllowed).
const pricingRegion = "us-east-1"

// Bedrock prices are split across two Price List service codes: AWS's own and
// open-weight models are under serviceBedrock, while models sold through AWS Marketplace
// (Claude, GPT-5/6, Palmyra, Pegasus, ...) are under serviceMarketplace. The API can lag
// a model launch, so a brand-new model may be in neither and resolves to CostUnknown.
const (
	serviceBedrock     = "AmazonBedrock"
	serviceMarketplace = "AmazonBedrockFoundationModels"
)

// usageTypeRegionPrefixRe strips the Price List usage type's region shorthand (e.g.
// "USE1-", "EU-", "APS4-", "SAE1-") — always a leading run of uppercase letters/digits,
// distinct from the model id that follows.
var usageTypeRegionPrefixRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*-`)

// AWS's Bedrock Price List uses two incompatible naming conventions for the same
// models, and this package has to bridge both to Bedrock's own model ids:
//
//   - Current-generation ("mantle") entries: a dotted, lowercase id matching Bedrock's
//     own model id space, e.g. "qwen.qwen3-next-80b-a3b-instruct-mantle-input-tokens-standard",
//     with an explicit service_tier attribute (standard/priority/batch/flex).
//   - Legacy entries: a bare PascalCase family name with no dot, e.g.
//     "NovaLite-input-tokens" or "Llama4-Maverick-17B-input-tokens-batch", with no
//     service_tier attribute — the tier (if any) is only encoded as a usage-type suffix.
//
// bedrockPriceBaseID extracts the base id and on-demand tier from a usage type,
// handling both forms. It intentionally rejects anything beyond a clean tier suffix
// (cache-read/cross-region/custom-model/ProvisionedThroughput/Customization/RFT-Training
// SKUs share the same base name) so those variant prices can never be mistaken for the
// plain on-demand price.
func bedrockPriceBaseID(usageType string) (base, direction, tier string, ok bool) {
	s := usageTypeRegionPrefixRe.ReplaceAllString(usageType, "")

	var rest string
	if before, after, found := strings.Cut(s, "-mantle-"); found {
		base = strings.ToLower(before)
		rest = after
	} else {
		m := legacyDirectionRe.FindStringIndex(s)
		if m == nil {
			return "", "", "", false
		}
		base = strings.ToLower(s[:m[0]])
		rest = s[m[0]+1:] // +1 skips the leading "-" the regex matched on
	}

	// Nova Sonic's text-token SKUs are named "NovaSonic2.5-text-...", while the model id
	// is "nova-2-5-sonic".
	if m := novaSonicTextRe.FindStringSubmatch(base); m != nil {
		base = "nova-" + m[1] + "-sonic"
	}

	var tail string
	switch {
	case strings.HasPrefix(rest, "input-tokens"):
		direction = directionInput
		tail = rest[len("input-tokens"):]
	case strings.HasPrefix(rest, "output-tokens"):
		direction = directionOutput
		tail = rest[len("output-tokens"):]
	default:
		return "", "", "", false
	}
	if tail == "" {
		return base, direction, "", true
	}
	for _, t := range []string{"standard", "priority", "batch", "flex"} {
		if tail == "-"+t {
			return base, direction, t, true
		}
	}
	return "", "", "", false
}

var legacyDirectionRe = regexp.MustCompile(`-(?:input-tokens|output-tokens)`)

var novaSonicTextRe = regexp.MustCompile(`^novasonic(\d+\.\d+)-text$`)

// zeroMinorRe matches a ".0" minor version, which Bedrock ids omit ("Nova2.0Lite" in the
// Price List is "nova-2-lite").
var zeroMinorRe = regexp.MustCompile(`(\d)\.0(\D|$)`)

// trailingNoiseRe strips id suffixes that are noise for matching, not part of the
// model family/size: API version markers ("-v1:0"), context-window/modality markers
// (":128k", ":8k", ":mm"), and release-date stamps ("-20240307"). Applied repeatedly
// so several can chain, e.g. "claude-3-haiku-20240307-v1:0" strips both.
var trailingNoiseRe = regexp.MustCompile(`(?:-v?\d+:\d+|:(?:\d+k|mm)|-\d{8})$`)

func stripTrailingNoise(id string) string {
	for {
		loc := trailingNoiseRe.FindStringIndex(id)
		if loc == nil {
			return id
		}
		id = id[:loc[0]]
	}
}

// normalizeKey lowercases and strips every non-alphanumeric character, collapsing the
// separator differences between id spaces ("." vs "-" vs ":" vs PascalCase word breaks).
func normalizeKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// candidateKeys returns the normalized key(s) a base id could be found under: the full
// id, plus (for dotted ids like "amazon.nova-lite" or "meta.llama3-1-70b-instruct") the
// portion after the first dot. Bedrock's own dotted ids and the Price List's dotted
// "mantle" ids share this shape; legacy PascalCase Price List names have no dot, so
// they only ever produce one key. Two keys are needed because some vendor prefixes
// matter for matching (Bedrock's "amazon." doesn't appear in legacy names like
// "NovaLite") while others coincide with the family name anyway (Price List's
// "DeepSeek-R1" already includes the vendor word that Bedrock's "deepseek." supplies).
func candidateKeys(id string) []string {
	id = zeroMinorRe.ReplaceAllString(stripTrailingNoise(id), "$1$2")
	keys := []string{normalizeKey(id)}
	if _, after, found := strings.Cut(id, "."); found {
		if stripped := normalizeKey(after); stripped != keys[0] {
			keys = append(keys, stripped)
		}
	}
	return keys
}

var yearMonthRe = regexp.MustCompile(`-\d{4}$`)

// lookupKeys is candidateKeys plus, as a last resort, the keys without a YYMM release
// stamp: the legacy name "MistralLarge" is "mistral-large-2402" in Bedrock. Only lookups
// use it, since other entries ("PixtralLarge2502") need the stamp to match.
func lookupKeys(id string) []string {
	keys := candidateKeys(id)
	if base := stripTrailingNoise(id); yearMonthRe.MatchString(base) {
		keys = append(keys, candidateKeys(yearMonthRe.ReplaceAllString(base, ""))...)
	}
	return keys
}

// pricingCatalog is a snapshot of Bedrock's US on-demand and flex-tier pricing, built
// entirely from the AWS Price List API — no hardcoded model data. Keys are normalized
// (see normalizeKey/candidateKeys) so both Price List naming conventions resolve to the
// same entry.
type pricingCatalog struct {
	inputPricePer1M      map[string]float64
	outputPricePer1M     map[string]float64
	flexInputPricePer1M  map[string]float64
	flexOutputPricePer1M map[string]float64
	flexCapable          map[string]bool
	marketplace          marketplaceCatalog
}

// newPricingCatalog returns an empty catalog with every map initialized (never nil) — the
// shape both fetchPricingCatalog's happy path and its caller's fetch-failure fallback
// (bedrock.go) need. Sharing this constructor is what caught the fallback silently omitting
// outputPricePer1M/flexOutputPricePer1M, which fetchPricingCatalog always populated.
func newPricingCatalog() *pricingCatalog {
	return &pricingCatalog{
		inputPricePer1M:      map[string]float64{},
		outputPricePer1M:     map[string]float64{},
		flexInputPricePer1M:  map[string]float64{},
		flexOutputPricePer1M: map[string]float64{},
		flexCapable:          map[string]bool{},
	}
}

// fetchPricingCatalog queries the AWS Price List API for Amazon Bedrock's us-east-1
// on-demand catalog and derives per-model standard and flex-tier input pricing.
func fetchPricingCatalog(ctx context.Context, pc *pricing.Client) (*pricingCatalog, error) {
	cat := newPricingCatalog()

	err := forEachPriceEntry(ctx, pc, serviceBedrock, func(e priceListEntry) {
		base, direction, tier, ok := bedrockPriceBaseID(e.Product.Attributes.UsageType)
		if !ok {
			return
		}
		// The usage-type tail (see bedrockPriceBaseID) and the service_tier
		// attribute are two independent signals for the same thing on "mantle"
		// entries; legacy entries only ever carry it via the usage-type tail.
		effTier := e.Product.Attributes.ServiceTier
		if effTier == "" {
			effTier = tier
		}
		if effTier == "flex" {
			for _, k := range candidateKeys(base) {
				cat.flexCapable[k] = true
			}
			if price := firstOnDemandPricePer1K(e); price > 0 {
				dst := cat.flexInputPricePer1M
				if direction != directionInput {
					dst = cat.flexOutputPricePer1M
				}
				for _, k := range candidateKeys(base) {
					dst[k] = price * 1000
				}
			}
			return
		}
		if effTier != "standard" && effTier != "" {
			return
		}
		price := firstOnDemandPricePer1K(e)
		if price <= 0 {
			return
		}
		dst := cat.inputPricePer1M
		if direction != directionInput {
			dst = cat.outputPricePer1M
		}
		for _, k := range candidateKeys(base) {
			dst[k] = price * 1000 // $/1K tokens -> $/1M tokens
		}
	})
	if err != nil {
		return nil, err
	}
	return cat, nil
}

// forEachPriceEntry calls fn for every pricingRegion product under serviceCode.
func forEachPriceEntry(ctx context.Context, pc *pricing.Client, serviceCode string, fn func(priceListEntry)) error {
	paginator := pricing.NewGetProductsPaginator(pc, &pricing.GetProductsInput{
		ServiceCode: aws.String(serviceCode),
		Filters: []pricingtypes.Filter{
			{Type: pricingtypes.FilterTypeTermMatch, Field: aws.String("regionCode"), Value: aws.String(pricingRegion)},
		},
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("get products (%s): %w", serviceCode, err)
		}
		for _, raw := range page.PriceList {
			var e priceListEntry
			if err := json.Unmarshal([]byte(raw), &e); err != nil {
				continue
			}
			fn(e)
		}
	}
	return nil
}

// priceListEntry is the subset of a Price List product JSON blob (one element of
// GetProductsOutput.PriceList) this package reads. See:
// https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/using-price-list-query-api.html
type priceListEntry struct {
	Product struct {
		Attributes struct {
			UsageType   string `json:"usagetype"`
			ServiceTier string `json:"service_tier"`
			Model       string `json:"model"`   // marketplace entries only
			Feature     string `json:"feature"` // marketplace entries only
		} `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]struct {
			PriceDimensions map[string]struct {
				Unit         string `json:"unit"`
				PricePerUnit struct {
					USD string `json:"USD"`
				} `json:"pricePerUnit"`
			} `json:"priceDimensions"`
		} `json:"OnDemand"`
	} `json:"terms"`
}

func firstOnDemandPricePer1K(e priceListEntry) float64 {
	for _, term := range e.Terms.OnDemand {
		for _, dim := range term.PriceDimensions {
			if v, err := strconv.ParseFloat(dim.PricePerUnit.USD, 64); err == nil {
				return v
			}
		}
	}
	return 0
}

// keysMatch compares two normalized keys with a same-family prefix match, tolerating
// suffix drift between id spaces (see https://github.com/aws/aws-sdk-go-v2/issues/3397).
// Guards against short/generic keys matching unrelated families (e.g. bare "nova"
// matching every Nova variant) by requiring a minimum shared length, and against a
// prefix match swallowing into an adjacent version/size number (e.g. "mistrallarge"
// incorrectly matching "mistrallarge3675binstruct") by requiring the longer key not
// continue with a digit right where the shorter one ends.
func keysMatch(a, b string) bool {
	if a == b {
		return true
	}
	shorter, longer := a, b
	if len(a) > len(b) {
		shorter, longer = b, a
	}
	if len(shorter) < 8 || !strings.HasPrefix(longer, shorter) {
		return false
	}
	if len(longer) == len(shorter) {
		return true
	}
	return longer[len(shorter)] < '0' || longer[len(shorter)] > '9'
}

// lookup finds the first catalog entry matching any candidate key of id, trying exact
// matches (over all candidates) before falling back to the fuzzy keysMatch.
func lookup[V any](cat map[string]V, id string) (V, bool) {
	return lookupCands(cat, lookupKeys(id))
}

// lookupCands is lookup's core against an already-computed candidate-key list — split out
// so a caller resolving several catalogs for the same id (see pricesFor) can compute
// candidateKeys once instead of once per catalog.
func lookupCands[V any](cat map[string]V, cands []string) (V, bool) {
	for _, c := range cands {
		if v, ok := cat[c]; ok {
			return v, true
		}
	}
	for _, c := range cands {
		for k, v := range cat {
			if keysMatch(c, k) {
				return v, true
			}
		}
	}
	var zero V
	return zero, false
}

// inputCostPer1M returns the on-demand input price per 1M tokens for a Bedrock base
// model id (region prefix already stripped), or CostUnknown if the catalog has no match.
func (cat *pricingCatalog) inputCostPer1M(baseModelID string) float64 {
	if price, ok := lookup(cat.inputPricePer1M, baseModelID); ok {
		return price
	}
	return CostUnknown
}

// flexCostPer1M returns the flex-tier input price per 1M tokens for a Bedrock base
// model id (region prefix already stripped), or CostUnknown if the catalog has no match.
func (cat *pricingCatalog) flexCostPer1M(baseModelID string) float64 {
	if price, ok := lookup(cat.flexInputPricePer1M, baseModelID); ok {
		return price
	}
	return CostUnknown
}

// isFlexCapable reports whether a Bedrock base model id (region prefix already
// stripped) appears in the Price List catalog with a flex-tier SKU.
func (cat *pricingCatalog) isFlexCapable(baseModelID string) bool {
	_, ok := lookup(cat.flexCapable, baseModelID)
	return ok
}

// pricesFor resolves all five pricing/flex-capability lookups for one base model id at
// once, computing candidateKeys — a regex-strip-and-normalize pass, and on a catalog miss a
// full fuzzy scan of the map — exactly once instead of once per lookup. inputCostPer1M/
// outputCostPer1M/flexCostPer1M/flexOutputCostPer1M/isFlexCapable each independently redid
// this; callers building a ModelOption for every model in the catalog (bedrock.go's
// FetchModels, run twice: once per foundation model, once per inference profile) called all
// five back to back for the same id, so this replaces 5x the work with 1x.
func (cat *pricingCatalog) pricesFor(baseModelID string) (inPrice, outPrice, flexIn, flexOut float64, flexCapable bool) {
	cands := lookupKeys(baseModelID)
	priceOr := func(m map[string]float64) float64 {
		if v, ok := lookupCands(m, cands); ok {
			return v
		}
		return CostUnknown
	}
	inPrice = priceOr(cat.inputPricePer1M)
	outPrice = priceOr(cat.outputPricePer1M)
	flexIn = priceOr(cat.flexInputPricePer1M)
	flexOut = priceOr(cat.flexOutputPricePer1M)
	_, flexCapable = lookupCands(cat.flexCapable, cands)
	return
}
