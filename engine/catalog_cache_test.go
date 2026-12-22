package engine

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
)

func TestTheCatalogIsReadAgainOnlyWhenItsFileChanges(t *testing.T) {
	f := newRoutingFixture(t)
	eng := f.engine(t, Options{})
	first, err := eng.loadCatalog(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := eng.loadCatalog(t.Context(), true); again != first {
		t.Fatal("read an unchanged file again")
	}
	added := f.seed.Models[sharedModel]
	added.ID = "openai/new-model"
	f.seed.Models[added.ID] = added
	if err := catalog.WriteCatalogCache(eng.catalogPath, &f.seed); err != nil {
		t.Fatal(err)
	}
	if changed, err := eng.loadCatalog(t.Context(), true); err != nil || changed.ModelsByID[added.ID].ID == "" {
		t.Fatalf("missed the new file: %v", err)
	}
}

// Every request shares the compiled catalog, so none may change it. The race
// detector finds writes that restore what they changed.
func TestRequestsDoNotChangeTheSharedCatalog(t *testing.T) {
	f := newRoutingFixture(t)
	f.configure("openrouter")
	eng := f.engine(t, Options{})
	compiled, err := eng.loadCatalog(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(compiled)
	if err != nil {
		t.Fatal(err)
	}
	var requests sync.WaitGroup
	for range 8 {
		requests.Go(func() {
			if _, err := ask(eng, Preference{}); err != nil {
				t.Error(err)
			}
			if _, err := eng.ListModels(t.Context(), "", false); err != nil {
				t.Error(err)
			}
			if _, err := eng.ExplainRoute(t.Context(), SelectionRequest{}); err != nil {
				t.Error(err)
			}
			eng.Gateways(t.Context())
			eng.Preflight(t.Context())
			if _, err := eng.ModelProviders(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	requests.Wait()
	if after, _ := json.Marshal(compiled); string(after) != string(before) {
		t.Fatal("a request changed the shared catalog")
	}
}
