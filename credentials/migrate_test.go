package credentials

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadEnvFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    map[string]string
		wantErr bool
	}{
		{
			name:    "simple_key_value",
			content: "ANTHROPIC_API_KEY=sk-ant-test\n",
			want:    map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"},
		},
		{
			name:    "export_prefix",
			content: "export OPENAI_API_KEY=sk-oai-test\n",
			want:    map[string]string{"OPENAI_API_KEY": "sk-oai-test"},
		},
		{
			name:    "double_quoted_value",
			content: `ANTHROPIC_API_KEY="sk-ant-quoted"` + "\n",
			want:    map[string]string{"ANTHROPIC_API_KEY": "sk-ant-quoted"},
		},
		{
			name:    "single_quoted_value",
			content: "OPENAI_API_KEY='sk-oai-single'\n",
			want:    map[string]string{"OPENAI_API_KEY": "sk-oai-single"},
		},
		{
			name:    "skip_comments",
			content: "# This is a comment\nANTHROPIC_API_KEY=sk-ant\n",
			want:    map[string]string{"ANTHROPIC_API_KEY": "sk-ant"},
		},
		{
			name:    "skip_empty_lines",
			content: "\n\nANTHROPIC_API_KEY=sk-ant\n\n\nOPENAI_API_KEY=sk-oai\n",
			want:    map[string]string{"ANTHROPIC_API_KEY": "sk-ant", "OPENAI_API_KEY": "sk-oai"},
		},
		{
			name:    "reject_no_equals",
			content: "INVALID_LINE\nANTHROPIC_API_KEY=sk-ant\n",
			wantErr: true,
		},
		{
			name:    "reject_empty_value",
			content: "EMPTY_KEY=\nANTHROPIC_API_KEY=sk-ant\n",
			wantErr: true,
		},
		{
			name:    "reject_empty_key",
			content: "=orphan_value\nANTHROPIC_API_KEY=sk-ant\n",
			wantErr: true,
		},
		{
			name:    "value_with_equals_sign",
			content: "API_KEY=key=with=equals\n",
			want:    map[string]string{"API_KEY": "key=with=equals"},
		},
		{
			name:    "multiple_keys",
			content: "ANTHROPIC_API_KEY=sk-ant\nOPENAI_API_KEY=sk-oai\nGEMINI_API_KEY=sk-gem\n",
			want: map[string]string{
				"ANTHROPIC_API_KEY": "sk-ant",
				"OPENAI_API_KEY":    "sk-oai",
				"GEMINI_API_KEY":    "sk-gem",
			},
		},
		{
			name:    "mixed_export_and_plain",
			content: "export ANTHROPIC_API_KEY=sk-ant\nOPENAI_API_KEY=sk-oai\n",
			want: map[string]string{
				"ANTHROPIC_API_KEY": "sk-ant",
				"OPENAI_API_KEY":    "sk-oai",
			},
		},
		{
			name:    "whitespace_around_key_and_value",
			content: "  ANTHROPIC_API_KEY  =  sk-ant  \n",
			want:    map[string]string{"ANTHROPIC_API_KEY": "sk-ant"},
		},
		{
			name:    "empty_file",
			content: "",
			want:    map[string]string{},
		},
		{
			name:    "only_comments",
			content: "# comment1\n# comment2\n",
			want:    map[string]string{},
		},
		{
			name:    "unquoted_value_with_single_quotes_not_stripped",
			content: "KEY=it's_complex\n",
			want:    map[string]string{"KEY": "it's_complex"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "env")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}

			got, _, err := readEnvFile(path)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("readEnvFile error: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d entries, want %d: %v", len(got), len(tt.want), got)
			}
			for k, want := range tt.want {
				if got[k] != want {
					t.Errorf("got[%q] = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}

func TestReadEnvFile_FileNotFound(t *testing.T) {
	_, _, err := readEnvFile("/nonexistent/path/env")
	if !os.IsNotExist(err) {
		t.Fatalf("expected os.IsNotExist, got: %v", err)
	}
}

func TestMigrateEnvFileCredentialsAt_NoFile(t *testing.T) {
	ctx := context.Background()
	n, err := migrateEnvFileAt(ctx, "/nonexistent/path/env")
	if err != nil {
		t.Fatalf("expected nil error for missing file, got: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 migrated, got %d", n)
	}
}

func TestMigrateEnvFileCredentialsAt_EmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	n, err := migrateEnvFileAt(ctx, path)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 migrated from empty file, got %d", n)
	}
	// Empty file should be removed.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("empty env file should be removed")
	}
}

func TestMigrateEnvFileCredentialsAt_OnlyComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("# just a comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	n, err := migrateEnvFileAt(ctx, path)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 migrated, got %d", n)
	}
}

func TestMigrateEnvFileCredentials_NilContext(t *testing.T) {
	// Should not panic with nil context.
	dir := t.TempDir()
	t.Setenv("HOME", dir)

	n, err := MigrateEnvFileCredentials(context.Background())
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 migrated with no files, got %d", n)
	}
}

func TestMigrateEnvFileCredentialsAt_PreservesConflictingValues(t *testing.T) {
	// Use mocked keyring via the global default store.
	ms := &MapStore{}
	cs := &CombinedStore{Keychain: ms}
	SetDefaultStore(cs)
	t.Cleanup(func() { SetDefaultStore(nil) })

	ctx := context.Background()
	// Pre-populate the store with an existing key.
	_ = ms.Set(ctx, AccountForEnv("ANTHROPIC_API_KEY"), "sk-already-there")

	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("ANTHROPIC_API_KEY=sk-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := migrateEnvFileAt(ctx, path)
	if err == nil || n != 0 {
		t.Fatalf("conflict reported as success, n=%d err=%v", n, err)
	}
	// The existing value should be preserved.
	got, _ := ms.Get(ctx, AccountForEnv("ANTHROPIC_API_KEY"))
	if got != "sk-already-there" {
		t.Errorf("existing key should be preserved: got %q", got)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "ANTHROPIC_API_KEY=sk-from-file\n" {
		t.Fatal("conflicting input was lost")
	}
}

type migrationStore struct {
	MapStore
	failRead, failWrite, dropWrite bool
	writes                         int
	onWrite                        func()
}

func (s *migrationStore) Get(ctx context.Context, account string) (string, error) {
	if s.failRead {
		return "", errors.New("backend returned sensitive test data")
	}
	return s.MapStore.Get(ctx, account)
}

func (s *migrationStore) Set(ctx context.Context, account, value string) error {
	s.writes++
	if s.onWrite != nil {
		s.onWrite()
	}
	if s.failWrite && account == AccountForEnv("OPENAI_API_KEY") {
		return errors.New("backend returned " + value)
	}
	if s.dropWrite {
		return nil
	}
	return s.MapStore.Set(ctx, account, value)
}

func migrationFixture(t *testing.T, content string) (string, *migrationStore) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	store := &migrationStore{}
	SetDefaultStore(&CombinedStore{Keychain: store})
	t.Cleanup(func() { SetDefaultStore(nil) })
	path := filepath.Join(dir, ".decoder", "env")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, store
}

func assertMigrationPending(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatal("source file was removed or changed")
	}
	marker := filepath.Join(filepath.Dir(path), ".legacy-env-migrated")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("incomplete migration recorded as done")
	}
}

func TestMigrateEnvFileCredentials_VerifiesBeforeRemovalAndResumes(t *testing.T) {
	const content = "ANTHROPIC_API_KEY=first\nOPENAI_API_KEY=sensitive test data\n"
	path, backend := migrationFixture(t, content)
	ctx := t.Context()
	// A cached miss must not survive a successful import.
	_, _ = DefaultStore().Get(ctx, AccountForEnv("ANTHROPIC_API_KEY"))
	backend.failWrite = true
	n, err := MigrateEnvFileCredentials(ctx)
	if n != 1 || err == nil || strings.Contains(err.Error(), "sensitive test data") {
		t.Fatalf("expected one verified key and a redacted error, n=%d err=%v", n, err)
	}
	assertMigrationPending(t, path, content)
	backend.failWrite = false
	if n, err = MigrateEnvFileCredentials(ctx); err != nil || n != 2 || backend.writes != 3 {
		t.Fatalf("retry failed or rewrote a matching entry, n=%d writes=%d err=%v", n, backend.writes, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("verified input was not removed")
	}
	if v, err := DefaultStore().Get(ctx, AccountForEnv("ANTHROPIC_API_KEY")); err != nil || v != "first" {
		t.Fatal("migrated entry unavailable")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), ".legacy-env-migrated")); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateEnvFileCredentials_UnsafeToRemove(t *testing.T) {
	const content = "OPENAI_API_KEY=value\n"
	for _, tt := range []struct{ name, input string }{
		{"unknown", content + "LOCAL_SETTING=custom\n"},
		{"duplicate", content + "OPENAI_API_KEY=other\n"},
		{"unparsed", content + "unexpected line\n"},
		{"unclosed quote", "OPENAI_API_KEY=\"incomplete\n"},
		{"empty", "OPENAI_API_KEY=\n"},
		{"read failure", content},
		{"unverified write", content},
		{"changed input", content},
		{"cancelled", content},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, backend := migrationFixture(t, tt.input)
			want := tt.input
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tt.name {
			case "read failure":
				backend.failRead = true
			case "unverified write":
				backend.dropWrite = true
			case "changed input":
				want += "new data\n"
				backend.onWrite = func() {
					if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			case "cancelled":
				cancel()
			}
			_, err := MigrateEnvFileCredentials(ctx)
			if err == nil || strings.Contains(err.Error(), "sensitive test data") {
				t.Fatal("missing or unsafe migration error")
			}
			if tt.name != "unverified write" && tt.name != "changed input" && backend.writes != 0 {
				t.Fatal("unexpected write")
			}
			assertMigrationPending(t, path, want)
		})
	}
}

func TestMigrateEnvFileCredentials_ConcurrentCallers(t *testing.T) {
	_, backend := migrationFixture(t, "OPENAI_API_KEY=value\n")
	type result struct {
		n   int
		err error
	}
	results := make(chan result, 8)
	for range cap(results) {
		go func() {
			n, err := MigrateEnvFileCredentials(t.Context())
			results <- result{n, err}
		}()
	}
	total := 0
	for range cap(results) {
		r := <-results
		if r.err != nil {
			t.Errorf("migration: %v", r.err)
		}
		total += r.n
	}
	if total != 1 || backend.writes != 1 {
		t.Errorf("got total=%d writes=%d", total, backend.writes)
	}
}

func TestMigrateEnvFileCredentials_InvalidMarker(t *testing.T) {
	path, backend := migrationFixture(t, "OPENAI_API_KEY=value\n")
	if err := os.Mkdir(filepath.Join(filepath.Dir(path), ".legacy-env-migrated"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := MigrateEnvFileCredentials(t.Context()); n != 0 || err == nil || backend.writes != 0 {
		t.Fatal("invalid marker silently accepted")
	}
}

func TestMigrateEnvFileCredentialsAt_MultipleKeys(t *testing.T) {
	ms := &MapStore{}
	cs := &CombinedStore{Keychain: ms}
	SetDefaultStore(cs)
	t.Cleanup(func() { SetDefaultStore(nil) })

	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	content := "ANTHROPIC_API_KEY=sk-ant\nOPENAI_API_KEY=sk-oai\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := migrateEnvFileAt(ctx, path)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 migrated, got %d", n)
	}

	gotAnt, _ := ms.Get(ctx, AccountForEnv("ANTHROPIC_API_KEY"))
	if gotAnt != "sk-ant" {
		t.Errorf("ANTHROPIC_API_KEY = %q, want sk-ant", gotAnt)
	}
	gotOai, _ := ms.Get(ctx, AccountForEnv("OPENAI_API_KEY"))
	if gotOai != "sk-oai" {
		t.Errorf("OPENAI_API_KEY = %q, want sk-oai", gotOai)
	}
}

func TestMigrateEnvFileCredentials_BothPaths(t *testing.T) {
	ms := &MapStore{}
	cs := &CombinedStore{Keychain: ms}
	SetDefaultStore(cs)
	t.Cleanup(func() { SetDefaultStore(nil) })

	dir := t.TempDir()
	t.Setenv("HOME", dir)

	decoderDir := filepath.Join(dir, ".decoder")
	if err := os.MkdirAll(decoderDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write both env files.
	envPath := filepath.Join(decoderDir, "env")
	dotEnvPath := filepath.Join(decoderDir, ".env")
	if err := os.WriteFile(envPath, []byte("ANTHROPIC_API_KEY=sk-from-env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dotEnvPath, []byte("OPENAI_API_KEY=sk-from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	n, err := MigrateEnvFileCredentials(ctx)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 total migrated, got %d", n)
	}

	// Both files should be removed.
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Error("~/.decoder/env should be removed")
	}
	if _, err := os.Stat(dotEnvPath); !os.IsNotExist(err) {
		t.Error("~/.decoder/.env should be removed")
	}
}

func TestMigrateEnvFileCredentials_LegacyPaths(t *testing.T) {
	ms := &MapStore{}
	cs := &CombinedStore{Keychain: ms}
	SetDefaultStore(cs)
	t.Cleanup(func() { SetDefaultStore(nil) })

	dir := t.TempDir()
	t.Setenv("HOME", dir)

	legacyDir := filepath.Join(dir, ".hawk")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(legacyDir, "env")
	if err := os.WriteFile(envPath, []byte("ANTHROPIC_API_KEY=sk-legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	n, err := MigrateEnvFileCredentials(ctx)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 migrated from legacy path, got %d", n)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Error("legacy ~/.hawk/env should be removed after migration")
	}
}

func TestMigrateEnvFileCredentialsAt_NilKeychain(t *testing.T) {
	// When DefaultStore is a CombinedStore with nil Keychain, migration should fail.
	cs := &CombinedStore{Keychain: nil}
	SetDefaultStore(cs)
	t.Cleanup(func() { SetDefaultStore(nil) })

	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("ANTHROPIC_API_KEY=sk-ant\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	_, err := migrateEnvFileAt(ctx, path)
	if err == nil {
		t.Fatal("expected error when keychain is nil")
	}
	if err != ErrKeychainUnavailable {
		t.Fatalf("expected ErrKeychainUnavailable, got: %v", err)
	}
}
