package engine

import (
	"context"
	"testing"

	"github.com/GrayCodeAI/relay/credentials"
	"github.com/zalando/go-keyring"
)

// A provider's key can be stored under any of several names, and the others
// are then missing from the system keychain.
func TestRemovingAKeyWorksWithTheSystemKeychain(t *testing.T) {
	keyring.MockInit()
	ctx := context.Background()
	for _, provider := range []string{"anthropic", "gemini", "bedrock"} {
		store := credentials.NewCombinedStore()
		eng, err := New(Options{SecretStore: store, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for _, env := range eng.CredentialEnvKeys(provider) {
			t.Run(provider+" "+env, func(t *testing.T) {
				if err := store.Set(ctx, credentials.AccountForEnv(env), "synthetic-key-1234567890"); err != nil {
					t.Fatal(err)
				}
				if err := eng.RemoveCredential(ctx, provider); err != nil {
					t.Errorf("RemoveCredential = %v", err)
				}
				if secret, _ := store.Get(ctx, credentials.AccountForEnv(env)); secret != "" {
					t.Errorf("%s is still in the keychain", env)
				}
			})
		}
	}
}
