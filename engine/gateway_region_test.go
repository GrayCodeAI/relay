package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/zai"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// Changing the region of a Z.AI plan a second time must change its address too.
func TestARegionCanBeChangedAgain(t *testing.T) {
	const proxy = "http://127.0.0.1:1/zai"
	for _, tt := range []struct {
		provider, env, savedBase, region, want string
	}{
		{"zai_coding", "ZAI_CODING_API_KEY", zai.CodingChinaOpenAIBase, "international", zai.CodingInternationalOpenAIBase},
		{"zai_coding", "ZAI_CODING_API_KEY", zai.CodingInternationalOpenAIBase, "cn", zai.CodingChinaOpenAIBase},
		{"zai_payg", "ZAI_API_KEY", zai.GeneralChinaOpenAIBase, "international", zai.GeneralInternationalOpenAIBase},
		{"zai_payg", "ZAI_API_KEY", proxy, "cn", proxy},
	} {
		t.Run(tt.provider+" to "+tt.region, func(t *testing.T) {
			ctx := context.Background()
			store := &credentials.MapStore{}
			if err := store.Set(ctx, credentials.AccountForEnv(tt.env), "synthetic-key-1234567890"); err != nil {
				t.Fatal(err)
			}
			dir, models := t.TempDir(), catalog.SeedCatalog()
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &models); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{ZAIBaseURL: tt.savedBase, ZAICodingBaseURL: tt.savedBase})
			if err := eng.SetGatewayRegion(ctx, tt.provider, tt.region); err != nil {
				t.Fatal(err)
			}
			_, cfg, err := eng.loadRuntimeState(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Deployments[tt.provider+"-direct"].BaseURL; got != tt.want {
				t.Errorf("requests go to %s, want %s", got, tt.want)
			}
		})
	}
}
