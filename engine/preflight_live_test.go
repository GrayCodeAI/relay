package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/live"
	"github.com/GrayCodeAI/relay/credentials"
)

func TestPreflightDistinguishesLocalAndLiveReadiness(t *testing.T) {
	ctx := context.Background()
	eng := readyPreflightEngine(t, ctx)
	stubLiveProvider(t, "openai", func(map[string]string) ([]live.Entry, error) {
		return []live.Entry{{ID: catalog.GPT_4o}}, nil
	})

	local := eng.Preflight(ctx)
	if !local.Ready || local.LiveVerified {
		t.Fatalf("local preflight = %+v", local)
	}
	if formatted := FormatPreflight(local); !strings.Contains(formatted, "local checks passed") || !strings.Contains(formatted, "not checked") {
		t.Fatalf("local readiness label is ambiguous: %q", formatted)
	}

	live := eng.PreflightWithOptions(ctx, PreflightOptions{VerifyLive: true})
	if !live.Ready || !live.LiveVerified {
		t.Fatalf("live preflight = %+v", live)
	}
	if formatted := FormatPreflight(live); !strings.Contains(formatted, "provider access verified") || !strings.Contains(formatted, "chat not tested") {
		t.Fatalf("live readiness label missing: %q", formatted)
	}
}

func TestPreflightChecksSelectedProviderToolCapability(t *testing.T) {
	for _, test := range []struct {
		name       string
		capability catalog.CapabilityState
		ready      bool
		detail     string
	}{
		{"supported", catalog.CapabilitySupported, true, "openai/gpt-4o supports coding tools"},
		{"unsupported", catalog.CapabilityUnsupported, false, "openai/gpt-4o does not support tools; select another model"},
		{"unknown", catalog.CapabilityUnknown, false, "openai/gpt-4o tool support is unknown; refresh the catalog or select a verified model"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			eng := readyPreflightEngine(t, ctx)
			seed := catalog.SeedCatalog()
			for i := range seed.Offerings {
				if seed.Offerings[i].DeploymentID == "openai-direct" && seed.Offerings[i].CanonicalModelID == "openai/"+catalog.GPT_4o {
					seed.Offerings[i].Capabilities.FunctionCalling = test.capability
				}
			}
			if err := catalog.WriteCatalogCache(eng.catalogPath, &seed); err != nil {
				t.Fatal(err)
			}
			report := eng.PreflightWithOptions(ctx, PreflightOptions{RequireTools: true})
			if report.Ready != test.ready {
				t.Fatalf("ready = %v, want %v: %+v", report.Ready, test.ready, report)
			}
			status := CheckFail
			if test.ready {
				status = CheckOK
			}
			assertPreflightCheck(t, report, "model_tools", status, test.detail)
		})
	}
}

func TestSelectedModelToolsStateUsesActiveDeployment(t *testing.T) {
	compiled := &catalog.CompiledCatalog{
		ModelsByID: map[string]catalog.Model{
			"openai/shared": {ID: "openai/shared", ProviderID: "openai"},
		},
		OfferingsByDeployment: map[string][]catalog.ModelOffering{
			"openai-direct":    {{CanonicalModelID: "openai/shared", NativeModelID: "shared", Capabilities: catalog.CapabilitySet{FunctionCalling: catalog.CapabilityUnsupported}}},
			"anthropic-direct": {{CanonicalModelID: "openai/shared", NativeModelID: "shared", Capabilities: catalog.CapabilitySet{FunctionCalling: catalog.CapabilitySupported}}},
		},
	}
	if got := selectedModelToolsState(compiled, "openai", "openai/shared"); got != catalog.CapabilityUnsupported {
		t.Fatalf("active deployment tool state = %q, want unsupported", got)
	}
}

func TestCustomGatewayPreflightChecksDeclaredToolCapability(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities *CustomGatewayCapabilities
		ready        bool
		detail       string
	}{
		{"supported", &CustomGatewayCapabilities{Tools: true}, true, "private/model supports coding tools"},
		{"unsupported", &CustomGatewayCapabilities{Tools: false}, false, "private/model custom gateway declares tools unsupported; update its capability setting or select another gateway"},
		{"unknown", nil, false, "private/model tool support is unknown; declare tools capability for the custom gateway"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			eng, err := New(Options{
				SecretStore: &credentials.MapStore{}, StateDir: t.TempDir(),
				CustomGateways: []CustomGateway{{ID: "private", BaseURL: "https://private.example.test/v1", DefaultModel: "private/model", Capabilities: test.capabilities}},
			})
			if err != nil {
				t.Fatal(err)
			}
			status := CheckFail
			if test.ready {
				status = CheckOK
			}
			// The default model of the gateway counts even before it is saved.
			for range 2 {
				report := eng.PreflightWithOptions(ctx, PreflightOptions{RequireTools: true})
				if report.Ready != test.ready {
					t.Fatalf("ready = %v, want %v: %+v", report.Ready, test.ready, report)
				}
				assertPreflightCheck(t, report, "model_tools", status, test.detail)
				if err := eng.SetSelection(ctx, "private", "private/model"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLivePreflightFailsClosedWhenProviderProbeFails(t *testing.T) {
	ctx := context.Background()
	eng := readyPreflightEngine(t, ctx)
	stubLiveProvider(t, "openai", func(map[string]string) ([]live.Entry, error) {
		return nil, errors.New("authentication rejected")
	})
	report := eng.PreflightWithOptions(ctx, PreflightOptions{VerifyLive: true})
	if report.Ready || report.LiveVerified {
		t.Fatalf("failed provider probe reported ready: %+v", report)
	}
	for _, check := range report.Checks {
		if check.Name == "provider_live" && check.Status == CheckFail && strings.Contains(check.Detail, "verification failed") {
			return
		}
	}
	t.Fatalf("live failure check missing: %+v", report)
}

func TestLivePreflightRequiresSelectedModelInProviderList(t *testing.T) {
	ctx := context.Background()
	eng := readyPreflightEngine(t, ctx)
	stubLiveProvider(t, "openai", func(map[string]string) ([]live.Entry, error) {
		return []live.Entry{{ID: "different-live-model"}}, nil
	})
	report := eng.PreflightWithOptions(ctx, PreflightOptions{VerifyLive: true})
	if report.Ready || report.LiveVerified {
		t.Fatalf("missing selected live model reported ready: %+v", report)
	}
	for _, check := range report.Checks {
		if check.Name == "provider_live" && check.Status == CheckFail && strings.Contains(check.Detail, "not present") {
			return
		}
	}
	t.Fatalf("selected-model live failure check missing: %+v", report)
}

func TestCustomGatewayPreflightDoesNotRequireCatalog(t *testing.T) {
	ctx := context.Background()
	store := &credentials.MapStore{}
	if err := store.Set(ctx, credentials.AccountForEnv("PRIVATE_API_KEY"), "private-live-secret-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{
		SecretStore: store, StateDir: t.TempDir(),
		CustomGateways: []CustomGateway{{
			ID: "private", BaseURL: "https://private.example.test/v1",
			CredentialEnv: "PRIVATE_API_KEY", DefaultModel: "private/model",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSelection(ctx, "private", "private/model"); err != nil {
		t.Fatal(err)
	}
	report := eng.Preflight(ctx)
	if !report.Ready {
		t.Fatalf("custom-only local preflight requires catalog: %+v", report)
	}
	assertPreflightCheck(t, report, "catalog", CheckOK, "not required for selected custom gateway")
}

func readyPreflightEngine(t *testing.T, ctx context.Context) *Engine {
	t.Helper()
	store := &credentials.MapStore{}
	eng, err := New(Options{SecretStore: store, StateDir: t.TempDir(), CustomGateways: []CustomGateway{}})
	if err != nil {
		t.Fatal(err)
	}
	seed := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(eng.catalogPath, &seed); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, credentials.AccountForEnv("OPENAI_API_KEY"), "sk-live-preflight-1234567890"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSelection(ctx, "openai", catalog.GPT_4o); err != nil {
		t.Fatal(err)
	}
	return eng
}

func stubLiveProvider(t *testing.T, provider string, fetch live.FetchFunc) {
	t.Helper()
	previous := live.Registry[provider]
	live.Registry[provider] = fetch
	t.Cleanup(func() { live.Registry[provider] = previous })
}
