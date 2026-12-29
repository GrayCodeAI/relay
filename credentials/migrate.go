package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var envMigrationMu sync.Mutex

// MigrateEnvFileCredentials imports legacy .decoder and .hawk env files into
// the OS secret store. The count includes existing exact matches. On failure
// the current file is left intact and the import can be retried.
func MigrateEnvFileCredentials(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	envMigrationMu.Lock()
	defer envMigrationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	if !filepath.IsAbs(home) {
		return 0, errors.New("credentials: migration requires an absolute home directory")
	}
	marker := filepath.Join(home, ".decoder", ".legacy-env-migrated")
	if info, err := os.Lstat(marker); err == nil {
		if !info.Mode().IsRegular() {
			return 0, errors.New("credentials: invalid migration marker")
		}
		return 0, nil
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	total := 0
	for _, dir := range []string{".decoder", ".hawk"} {
		for _, name := range []string{"env", ".env"} {
			path := filepath.Join(home, dir, name)
			n, err := migrateEnvFileAt(ctx, path)
			total += n
			if err != nil {
				return total, fmt.Errorf("migrate %s: %w", path, err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return total, err
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return total, err
	}
	return total, os.WriteFile(marker, []byte("ok\n"), 0o600)
}

func migrateEnvFileAt(ctx context.Context, path string) (int, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("credentials: expected a regular file")
	}
	secrets, original, err := readEnvFile(path)
	if err != nil {
		return 0, err
	}
	migrated := 0
	if len(secrets) > 0 {
		cs, ok := DefaultStore().(*CombinedStore)
		if !ok || cs.Keychain == nil {
			return 0, ErrKeychainUnavailable
		}
		keys := slices.Sorted(maps.Keys(secrets))
		known := discoveryEnvKeys(ctx)
		for _, key := range keys {
			if !slices.Contains(known, key) {
				return 0, errors.New("credentials: separate unrelated settings before migration")
			}
		}
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return migrated, err
			}
			if err := importEnvCredential(ctx, cs, key, secrets[key]); err != nil {
				return migrated, err
			}
			migrated++
		}
	}
	if err := ctx.Err(); err != nil {
		return migrated, err
	}
	// An OS keychain prompt may have been open long enough for an editor
	// to change or replace the file. Never remove a different snapshot.
	current, err := os.Lstat(path)
	if err != nil {
		return migrated, err
	}
	if os.SameFile(info, current) {
		data, err := os.ReadFile(path)
		if err != nil {
			return migrated, err
		}
		if bytes.Equal(original, data) {
			return migrated, os.Remove(path)
		}
	}
	return migrated, errors.New("credentials: source changed during migration")
}

func importEnvCredential(ctx context.Context, cs *CombinedStore, key, secret string) error {
	account := AccountForEnv(key)
	// Bypass the read cache for both checks. Backend errors may contain a
	// rejected value, so only report the operation and the known key name.
	existing, err := cs.Keychain.Get(ctx, account)
	switch {
	case err == nil && existing == secret:
		cs.invalidateAccount(account)
		return nil
	case err == nil:
		return fmt.Errorf("credentials: conflicting keychain value for %s", key)
	case !errors.Is(err, ErrNotFound):
		return fmt.Errorf("credentials: could not read %s from the keychain", key)
	}
	if err := cs.Set(ctx, account, secret); err != nil {
		return fmt.Errorf("credentials: could not write %s to the keychain", key)
	}
	if got, err := cs.Keychain.Get(ctx, account); err != nil || got != secret {
		return fmt.Errorf("credentials: could not verify %s in the keychain", key)
	}
	return nil
}

func readEnvFile(path string) (map[string]string, []byte, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- fixed legacy paths under os.UserHomeDir
	if err != nil {
		return nil, nil, err
	}
	out := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if len(val) > 0 && (val[0] == '"' || val[0] == '\'') {
			if len(val) < 2 || val[len(val)-1] != val[0] {
				return nil, nil, fmt.Errorf("credentials: unmatched quote on line %d", i+1)
			}
			val = val[1 : len(val)-1]
		}
		if !ok || key == "" || strings.TrimSpace(val) == "" || out[key] != "" {
			return nil, nil, fmt.Errorf("credentials: invalid or duplicate assignment on line %d", i+1)
		}
		out[key] = val
	}
	return out, data, nil
}
