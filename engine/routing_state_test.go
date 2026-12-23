package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/provider/resilience"
)

const sharedModel = "openai/gpt-4o"

// routingFixture is openai/gpt-4o served by fake providers: OpenAI, and
// OpenRouter and Azure once configured.
type routingFixture struct {
	seed    catalog.Catalog
	config  config.ProviderConfig
	secrets map[string]string
	servers map[string]*fakeDeployment
}

type fakeDeployment struct {
	url    string
	status atomic.Int32
	calls  atomic.Int32
}

func newRoutingFixture(t *testing.T) *routingFixture {
	t.Helper()
	f := &routingFixture{seed: catalog.SeedCatalog(), secrets: map[string]string{}, servers: map[string]*fakeDeployment{}}
	f.seed.Offerings = append(f.seed.Offerings, catalog.ModelOffering{
		ID: "openrouter:" + sharedModel, CanonicalModelID: sharedModel, DeploymentID: "openrouter",
		NativeModelID: sharedModel, Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
	})
	f.config = config.ProviderConfig{ActiveProvider: "openai", ActiveModel: sharedModel, Deployments: map[string]config.DeploymentConfig{}}
	for _, id := range []string{"openai-direct", "openrouter", "openai-azure"} {
		fake := &fakeDeployment{}
		fake.status.Store(http.StatusOK)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fake.calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(fake.status.Load()))
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
		}))
		t.Cleanup(server.Close)
		fake.url = server.URL + "/v1"
		f.servers[id] = fake
	}
	f.configure("openai-direct")
	return f
}

func (f *routingFixture) configure(deployment string) {
	env := map[string]string{"openai-direct": "OPENAI_API_KEY", "openrouter": "OPENROUTER_API_KEY", "openai-azure": "AZURE_OPENAI_API_KEY"}[deployment]
	f.secrets[env] = "synthetic-secret-1234567890"
	if deployment == "openai-azure" {
		f.config.Deployments[deployment] = config.DeploymentConfig{Endpoint: f.servers[deployment].url, ModelMappings: map[string]string{sharedModel: "my-gpt-4o"}}
		return
	}
	f.config.Deployments[deployment] = config.DeploymentConfig{BaseURL: f.servers[deployment].url}
}

func (f *routingFixture) price(deployment string, pricing catalog.Pricing) {
	for i, offering := range f.seed.Offerings {
		if offering.DeploymentID == deployment && offering.CanonicalModelID == sharedModel {
			f.seed.Offerings[i].Pricing = pricing
		}
	}
}

func (f *routingFixture) calls(deployment string) int32 { return f.servers[deployment].calls.Load() }

func (f *routingFixture) engine(t *testing.T, opts Options) *Engine {
	t.Helper()
	opts.StateDir = t.TempDir()
	if err := catalog.WriteCatalogCache(filepath.Join(opts.StateDir, "model_catalog.json"), &f.seed); err != nil {
		t.Fatal(err)
	}
	store := &credentials.MapStore{}
	for env, value := range f.secrets {
		if err := store.Set(context.Background(), credentials.AccountForEnv(env), value); err != nil {
			t.Fatal(err)
		}
	}
	opts.SecretStore = store
	eng, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	writeProviderConfigFixture(t, eng.providerConfigPath, &f.config)
	return eng
}

func ask(eng *Engine, preference Preference) (*GenerateResponse, error) {
	return eng.Generate(context.Background(), GenerateRequest{Messages: []Message{{Role: "user", Content: "hi"}}, Preference: preference})
}

// With keys for both providers saved, a request must go to the chosen one.
func TestTheChosenProviderServesTheRequest(t *testing.T) {
	for _, tt := range []struct{ saved, asked, want string }{
		{"openai", "", "openai-direct"},
		{"openrouter", "", "openrouter"},
		{"openai", "openrouter", "openrouter"},
		{"openrouter", "openai", "openai-direct"},
	} {
		t.Run("saved "+tt.saved+" asked "+tt.asked, func(t *testing.T) {
			f := newRoutingFixture(t)
			f.configure("openrouter")
			f.config.ActiveProvider = tt.saved
			resp, err := ask(f.engine(t, Options{}), Preference{PreferredProvider: tt.asked})
			if err != nil {
				t.Fatal(err)
			}
			if f.calls(tt.want) != 1 || resp.Route.DeploymentID != tt.want {
				t.Fatalf("served by %+v; openai got %d calls, openrouter %d; want %s", resp.Route, f.calls("openai-direct"), f.calls("openrouter"), tt.want)
			}
		})
	}
}

func TestTheReportedProviderIsTheOneThatServed(t *testing.T) {
	f := newRoutingFixture(t)
	f.configure("openrouter")
	f.servers["openrouter"].status.Store(http.StatusPaymentRequired)
	resp, err := ask(f.engine(t, Options{}), Preference{PreferredProvider: "openrouter"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Route.Provider != "openai" || resp.Route.DeploymentID != "openai-direct" || resp.Route.Attempts != 2 {
		t.Fatalf("OpenAI answered after OpenRouter ran out of credit, but the route says %+v", resp.Route)
	}
}

// The catalog files Azure's deployment under OpenAI, but a user chooses "azure".
func TestTheChosenCloudPlatformServesTheRequest(t *testing.T) {
	for saved, want := range map[string]string{"azure": "openai-azure", "openai": "openai-direct"} {
		t.Run(saved, func(t *testing.T) {
			f := newRoutingFixture(t)
			f.configure("openai-azure")
			f.config.ActiveProvider = saved
			eng := f.engine(t, Options{})
			for range 10 {
				resp, err := ask(eng, Preference{})
				if err != nil {
					t.Fatal(err)
				}
				if resp.Route.DeploymentID != want || resp.Route.Provider != saved {
					t.Fatalf("%s was chosen, but the request went to %+v", saved, resp.Route)
				}
			}
		})
	}
}

// Azure, Bedrock and Vertex serve other companies' models. Choosing one of them
// must not send the request to the company that made the model.
func TestAChosenCloudPlatformGoesBeforeTheModelsMaker(t *testing.T) {
	for _, tt := range []struct{ provider, model, want string }{
		{"azure", "openai/gpt-4o", "openai-azure"},
		{"bedrock", "anthropic/claude-opus-4-6", "anthropic-bedrock"},
		{"vertex", "anthropic/claude-opus-4-6", "anthropic-vertex"},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			f := newRoutingFixture(t)
			for _, env := range []string{"ANTHROPIC_API_KEY", "AZURE_OPENAI_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "VERTEX_ACCESS_TOKEN"} {
				f.secrets[env] = "synthetic-secret-1234567890"
			}
			f.config.Deployments["openai-azure"] = config.DeploymentConfig{
				Endpoint: "http://127.0.0.1:1", ModelMappings: map[string]string{sharedModel: "my-gpt-4o"},
			}
			f.config.Deployments["anthropic-bedrock"] = config.DeploymentConfig{Region: "us-east-1"}
			f.config.Deployments["anthropic-vertex"] = config.DeploymentConfig{Region: "us-east5", ProjectID: "my-project"}
			decision, err := f.engine(t, Options{}).ExplainRoute(context.Background(), SelectionRequest{
				Preference: Preference{PreferredProvider: tt.provider, PreferredModelID: tt.model},
			})
			if err != nil {
				t.Fatal(err)
			}
			for i, option := range decision.Candidates {
				if first := option.Stage == 0; first != (option.DeploymentID == tt.want) {
					t.Errorf("candidate %d is %s in stage %d; only %s belongs in the first stage", i, option.DeploymentID, option.Stage, tt.want)
				}
			}
		})
	}
}

func TestAPolicyForTheExactModelOutranksTheSavedProvider(t *testing.T) {
	f := newRoutingFixture(t)
	f.configure("openrouter")
	f.config.Routing = &config.RoutingPolicy{Models: map[string][]config.RoutingStage{
		sharedModel: {{Deployments: []config.DeploymentChoice{{DeploymentID: "openrouter", Weight: 100}}}},
	}}
	if _, err := ask(f.engine(t, Options{}), Preference{}); err != nil {
		t.Fatal(err)
	}
	if f.calls("openrouter") != 1 {
		t.Fatal("the model's own routing policy was not followed")
	}
}

func TestADeadDeploymentIsPausedAcrossRequests(t *testing.T) {
	f := newRoutingFixture(t)
	f.servers["openai-direct"].status.Store(http.StatusInternalServerError)
	eng := f.engine(t, Options{})
	paused := false
	for range 8 {
		before := f.calls("openai-direct")
		_, err := ask(eng, Preference{})
		if err == nil {
			t.Fatal("a dead provider answered")
		}
		if paused = strings.Contains(err.Error(), "paused after repeated failures"); paused {
			if after := f.calls("openai-direct"); after != before {
				t.Fatalf("a paused deployment was called %d more times", after-before)
			}
			break
		}
	}
	if !paused {
		t.Fatal("eight failed requests did not pause the deployment")
	}
	decision, err := eng.ExplainRoute(context.Background(), SelectionRequest{})
	if err != nil || len(decision.Candidates) != 1 || !decision.Candidates[0].Paused {
		t.Fatalf("decision = %+v, %v; want the deployment paused", decision, err)
	}
}

func TestResponseCacheOutlivesARequest(t *testing.T) {
	f := newRoutingFixture(t)
	eng := f.engine(t, Options{EnableCaching: true})
	for range 3 {
		if _, err := ask(eng, Preference{}); err != nil {
			t.Fatal(err)
		}
	}
	if calls := f.calls("openai-direct"); calls != 1 {
		t.Fatalf("three identical requests made %d provider calls, want 1", calls)
	}
}

func TestRateLimitCountsEachProvidersRequests(t *testing.T) {
	f := newRoutingFixture(t)
	f.configure("openrouter")
	eng := f.engine(t, Options{EnableRateLimiting: true, RateLimitConfig: resilience.AdaptiveRateLimitConfig{RPMLimit: 1, MaxDelay: 1}})
	for _, provider := range []string{"openai", "openrouter"} {
		if _, err := ask(eng, Preference{PreferredProvider: provider}); err != nil {
			t.Fatalf("first request to %s: %v", provider, err)
		}
		if _, err := ask(eng, Preference{PreferredProvider: provider}); err == nil {
			t.Fatalf("a second request to %s passed a limit of one a minute", provider)
		}
	}
}

// A model picked for its capabilities must be one the user can use.
func TestCapabilityChoiceStaysWithConfiguredProviders(t *testing.T) {
	f := newRoutingFixture(t)
	f.config.ActiveModel = ""
	eng := f.engine(t, Options{})
	for _, intent := range []Intent{"fast", "balanced", "reasoning", "economical"} {
		route, err := eng.Resolve(context.Background(), SelectionRequest{Requirements: Requirements{MinimumContext: 1000}, Preference: Preference{Intent: intent}})
		if err != nil {
			t.Fatal(err)
		}
		if route.Provider != "openai" {
			t.Errorf("%s chose %s from %q, which has no key", intent, route.Model, route.Provider)
		}
	}
}

func TestExplainRoute(t *testing.T) {
	f := newRoutingFixture(t)
	f.price("openai-direct", rates(2, 8))
	ctx := context.Background()
	decision, err := f.engine(t, Options{}).ExplainRoute(ctx, SelectionRequest{Preference: Preference{PreferredModelID: "gpt-4o"}})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Reason != ReasonRequested || len(decision.Candidates) != 1 || *decision.Candidates[0].InputPricePer1M != 2 {
		t.Fatalf("decision = %+v", decision)
	}
	if !slices.Contains(decision.Excluded, RouteExclusion{DeploymentID: "openrouter", Provider: "openrouter", Reason: "not_configured"}) {
		t.Fatalf("excluded = %+v, want OpenRouter for lack of a key", decision.Excluded)
	}

	f.configure("openrouter")
	f.config.ActiveProvider = "openrouter"
	decision, err = f.engine(t, Options{}).ExplainRoute(ctx, SelectionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Reason != ReasonSaved || len(decision.Candidates) != 2 || decision.Candidates[0].DeploymentID != "openrouter" {
		t.Fatalf("decision = %+v, want the saved provider first", decision)
	}
	if decision.Candidates[0].InputPricePer1M != nil {
		t.Fatal("an unknown price was reported as a number")
	}
	if f.calls("openai-direct")+f.calls("openrouter") != 0 {
		t.Fatal("explaining a route called a provider")
	}
	text, _ := json.Marshal(decision)
	for _, private := range []string{"synthetic-secret", f.servers["openrouter"].url} {
		if strings.Contains(string(text), private) {
			t.Fatalf("the decision leaks %q: %s", private, text)
		}
	}
}

func TestExplainRouteKeepsAPrivateRequestPrivate(t *testing.T) {
	f := newRoutingFixture(t)
	f.secrets["OLLAMA_BASE_URL"] = f.servers["openai-direct"].url
	f.config.ActiveProvider = "ollama"
	f.seed.Offerings = append(f.seed.Offerings, catalog.ModelOffering{
		ID: "ollama-local:gpt-4o", CanonicalModelID: sharedModel, DeploymentID: "ollama-local",
		NativeModelID: "gpt-4o", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
	})
	decision, err := f.engine(t, Options{}).ExplainRoute(context.Background(), SelectionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Private || len(decision.Candidates) != 1 || !decision.Candidates[0].Local || *decision.Candidates[0].InputPricePer1M != 0 {
		t.Fatalf("decision = %+v, want only the local deployment, at no cost", decision)
	}
	if !slices.Contains(decision.Excluded, RouteExclusion{DeploymentID: "openai-direct", Provider: "openai", Reason: "private_request"}) {
		t.Fatalf("excluded = %+v", decision.Excluded)
	}
}
