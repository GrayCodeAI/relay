package identity

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// AnonymousUserIDFileName is the bare filename storing the UUID inside homeDir.
const AnonymousUserIDFileName = ".anonymous-user-id"

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var (
	idMemoMu sync.Mutex
	idMemo   = make(map[string]string)
)

// GetOrCreateAnonymousUserID returns the stable UUIDv4 scoped to homeDir
// (never derived from hardware, network, or git identity). Concurrent first-use
// initialization resolves deterministically via O_CREATE|O_EXCL reread, and a
// read-only home directory degrades safely to an in-memory ID for the process.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-anonymous-user-id.
func GetOrCreateAnonymousUserID(homeDir string) (string, error) {
	if strings.TrimSpace(homeDir) == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || strings.TrimSpace(homeDir) == "" {
			return newUUIDv4()
		}
	}
	file := filepath.Clean(filepath.Join(homeDir, AnonymousUserIDFileName))

	idMemoMu.Lock()
	if cached, ok := idMemo[file]; ok {
		idMemoMu.Unlock()
		return cached, nil
	}
	idMemoMu.Unlock()

	if existing, ok := readValidAnonymousID(file); ok {
		memoizeID(file, existing)
		return existing, nil
	}

	created, err := newUUIDv4()
	if err != nil {
		return "", err
	}

	if mkErr := os.MkdirAll(filepath.Dir(file), 0o700); mkErr == nil {
		f, openErr := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- home-scoped anonymous telemetry ID path
		if openErr == nil {
			_, _ = f.WriteString(created + "\n")
			_ = f.Close()
			memoizeID(file, created)
			return created, nil
		}
		// Another process created the file or a corrupt file exists: reread first.
		if winner, ok := readValidAnonymousID(file); ok {
			memoizeID(file, winner)
			return winner, nil
		}
		if errors.Is(openErr, os.ErrExist) {
			_ = os.WriteFile(file, []byte(created+"\n"), 0o600) // #nosec G304 -- overwrite invalid content under caller homeDir
		}
	}

	// Best-effort read-only home fallback still keeps one consistent in-memory ID.
	memoizeID(file, created)
	return created, nil
}

func memoizeID(file, id string) {
	idMemoMu.Lock()
	if prev, ok := idMemo[file]; !ok || prev == "" {
		idMemo[file] = id
	}
	idMemoMu.Unlock()
}

func readValidAnonymousID(file string) (string, bool) {
	raw, err := os.ReadFile(file) // #nosec G304 -- home-scoped anonymous telemetry ID path
	if err != nil {
		return "", false
	}
	trimmed := strings.ToLower(strings.TrimSpace(string(raw)))
	if !uuidPattern.MatchString(trimmed) {
		return "", false
	}
	return trimmed, true
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
