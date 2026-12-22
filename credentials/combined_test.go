package credentials

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestMain(m *testing.M) {
	keyring.MockInit()
	os.Exit(m.Run())
}

func TestCombinedStore_WritesKeychainOnly(t *testing.T) {
	store := NewCombinedStore()
	ctx := context.Background()
	if err := store.Set(ctx, AccountForEnv("OPENAI_API_KEY"), "sk-test"); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, AccountForEnv("OPENAI_API_KEY"))
	if err != nil || got != "sk-test" {
		t.Fatalf("Get = %q err = %v", got, err)
	}
}

func TestMigrateEnvFileCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	decoderDir := filepath.Join(dir, ".decoder")
	if err := os.MkdirAll(decoderDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(decoderDir, "env")
	if err := os.WriteFile(envPath, []byte("export ANTHROPIC_API_KEY=sk-ant-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	n, err := MigrateEnvFileCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("migrated = %d, want 1", n)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatal("old ~/.decoder/env should be removed after migration")
	}
	store := NewCombinedStore()
	got, err := store.Get(ctx, AccountForEnv("ANTHROPIC_API_KEY"))
	if err != nil || got != "sk-ant-test" {
		t.Fatalf("keychain read = %q err = %v", got, err)
	}
}

func TestAnEnvFileIsKeptWhenAKeyCouldNotBeStored(t *testing.T) {
	for name, tt := range map[string]struct {
		line     string
		keychain error
	}{
		"locked keychain": {"ANTHROPIC_API_KEY=synthetic-key-1", errors.New("keychain is locked")},
		"unknown name":    {"MY_OWN_API_KEY=synthetic-key-1", nil},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.keychain != nil {
				keyring.MockInitWithError(tt.keychain)
				t.Cleanup(keyring.MockInit)
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			path := filepath.Join(home, ".decoder", "env")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := MigrateEnvFileCredentials(context.Background()); (err != nil) != (tt.keychain != nil) {
				t.Errorf("MigrateEnvFileCredentials = %v", err)
			}
			if data, _ := os.ReadFile(path); string(data) != tt.line+"\n" {
				t.Errorf("the only copy of the key is gone; the file now holds %q", data)
			}
		})
	}
}
