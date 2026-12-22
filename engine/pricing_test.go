package engine

import (
	"context"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/llm"
)

func rates(input, output float64) catalog.Pricing {
	return catalog.Pricing{Status: catalog.PricingKnown, Currency: "USD", RatesPer1M: map[string]float64{"input_tokens": input, "output_tokens": output}}
}

func TestListedPriceIsKnownOnlyWhenSomeoneStatedIt(t *testing.T) {
	compiled := &catalog.CompiledCatalog{Catalog: &catalog.Catalog{}, OfferingsByDeployment: map[string][]catalog.ModelOffering{"openai-direct": {
		{CanonicalModelID: "openai/zero", NativeModelID: "zero", DeploymentID: "openai-direct", Pricing: catalog.Pricing{Status: catalog.PricingFree}},
		{CanonicalModelID: "openai/half", NativeModelID: "half", DeploymentID: "openai-direct", Pricing: catalog.Pricing{Status: catalog.PricingPartial, RatesPer1M: map[string]float64{"input_tokens": 1}}},
	}}}
	for _, tt := range []struct {
		name, provider string
		entry          catalog.ModelCatalogEntry
		input          float64
		known          bool
	}{
		{"priced", "openai", catalog.ModelCatalogEntry{ID: "m", InputPricePer1M: 2, OutputPricePer1M: 4}, 2, true},
		{"free by name", "openrouter", catalog.ModelCatalogEntry{ID: "x/model:free"}, 0, true},
		{"free by catalog", "openai", catalog.ModelCatalogEntry{ID: "zero"}, 0, true},
		{"on the user's machine", "ollama", catalog.ModelCatalogEntry{ID: "llama", ContextWindow: 8192}, 0, true},
		{"not published", "agnes", catalog.ModelCatalogEntry{ID: "agnes-2", InputPricePer1M: -1, OutputPricePer1M: -1, ContextWindow: 128000}, 0, false},
		{"metadata without a price", "openai", catalog.ModelCatalogEntry{ID: "new", ContextWindow: 128000}, 0, false},
		{"only the input price", "openai", catalog.ModelCatalogEntry{ID: "half"}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := modelsFromCatalogEntries(compiled, tt.provider, []catalog.ModelCatalogEntry{tt.entry}, "live", false, false)[0]
			if got.PriceKnown != tt.known || got.InputPricePer1M != tt.input {
				t.Fatalf("price %g known %v, want %g known %v", got.InputPricePer1M, got.PriceKnown, tt.input, tt.known)
			}
		})
	}
}

func TestEconomicalDoesNotTakeAnUnknownPriceForFree(t *testing.T) {
	model := func(id string) catalog.Model { return catalog.Model{ID: id, ProviderID: "openai"} }
	offering := func(id string, pricing catalog.Pricing) []catalog.ModelOffering {
		return []catalog.ModelOffering{{CanonicalModelID: id, DeploymentID: "openai-direct", Pricing: pricing}}
	}
	compiled := &catalog.CompiledCatalog{
		DeploymentsByID: map[string]catalog.Deployment{"openai-direct": {ID: "openai-direct", ProviderID: "openai"}},
		ModelsByID:      map[string]catalog.Model{"openai/a-unknown": model("openai/a-unknown"), "openai/b-cheap": model("openai/b-cheap"), "openai/c-dear": model("openai/c-dear")},
		OfferingsByCanonicalModel: map[string][]catalog.ModelOffering{
			"openai/a-unknown": offering("openai/a-unknown", catalog.Pricing{Status: catalog.PricingUnknown}),
			"openai/b-cheap":   offering("openai/b-cheap", rates(1, 2)),
			"openai/c-dear":    offering("openai/c-dear", rates(10, 20)),
		},
	}
	for name, configured := range map[string]map[string]config.DeploymentConfig{"configured": {"openai-direct": {}}, "nothing configured": nil} {
		if got, _ := selectCompatibleModel(compiled, SelectionRequest{Preference: Preference{Intent: llm.IntentEconomical}}, configured); got != "openai/b-cheap" {
			t.Errorf("%s: the economical choice is %q, want the cheapest model with a known price", name, got)
		}
	}
}

func TestMaximumCostRefusesWhatItCannotHold(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name    string
		pricing catalog.Pricing
		limits  Limits
		maximum float64
		refused bool
	}{
		{"fits", rates(1, 2), Limits{MaxOutputTokens: 1000}, 0.01, false},
		{"too dear", rates(1, 2), Limits{MaxOutputTokens: 1000}, 0.001, true},
		{"unknown price", catalog.Pricing{Status: catalog.PricingUnknown}, Limits{MaxOutputTokens: 1000}, 100, true},
		{"free", catalog.Pricing{Status: catalog.PricingFree, Currency: "USD"}, Limits{MaxOutputTokens: 1000}, 0.000001, false},
		{"no limit asked for", catalog.Pricing{Status: catalog.PricingUnknown}, Limits{}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRoutingFixture(t)
			f.price("openai-direct", tt.pricing)
			_, err := f.engine(t, Options{}).Generate(ctx, GenerateRequest{
				Messages: []Message{{Role: "user", Content: "hi"}}, Limits: tt.limits,
				Preference: Preference{PreferredProvider: "openai", MaximumCostUSD: tt.maximum},
			})
			if refused := IsCode(err, ErrorBudgetExceeded); refused != tt.refused || err != nil && !refused {
				t.Fatalf("error = %v, want refused %v", err, tt.refused)
			}
			if calls := f.calls("openai-direct") + f.calls("openrouter"); tt.refused && calls != 0 {
				t.Fatalf("a refused request reached a provider %d times", calls)
			}
		})
	}
	// The fallback's price counts too: a request may end up there.
	f := newRoutingFixture(t)
	f.price("openai-direct", rates(1, 2))
	f.price("openrouter", rates(1000, 2000))
	f.configure("openrouter")
	_, err := f.engine(t, Options{}).Generate(ctx, GenerateRequest{
		Messages: []Message{{Role: "user", Content: "hi"}}, Limits: Limits{MaxOutputTokens: 1000},
		Preference: Preference{PreferredProvider: "openai", MaximumCostUSD: 0.01},
	})
	if !IsCode(err, ErrorBudgetExceeded) {
		t.Fatalf("error = %v, want the dear fallback refused", err)
	}
}

func TestWorstCaseTokensCountsContinuations(t *testing.T) {
	req := GenerateRequest{Limits: Limits{MaxOutputTokens: 100, MaxContinuations: 2, MaxTotalOutputTokens: 1000}}
	prompt := estimateInputTokens(req)
	if in, out := worstCaseTokens(req, 0, false); in != prompt || out != 100 {
		t.Errorf("one exchange: %d in, %d out", in, out)
	}
	if in, out := worstCaseTokens(req, 0, true); in != 3*prompt+100+200 || out != 300 {
		t.Errorf("three exchanges: %d in, %d out", in, out)
	}
}
