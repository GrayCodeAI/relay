package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/engine"
)

// No test may see the machine's real keys, in its keychain or environment.
func TestMain(m *testing.M) {
	credentials.SetDefaultStore(&credentials.MapStore{})
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		for _, part := range []string{"KEY", "TOKEN", "SECRET", "BASE_URL"} {
			if strings.Contains(name, part) {
				_ = os.Unsetenv(name)
			}
		}
	}
	// Nor may one reach a real provider.
	_ = os.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	os.Exit(m.Run())
}

const syntheticKey = "sk-synthetic-000000000000000000000000"

// stateDir has a model list and nothing else.
func stateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	seed := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &seed); err != nil {
		t.Fatal(err)
	}
	return dir
}

func cli(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(t.Context(), args, "", strings.NewReader(stdin), &out, &errs)
	return code, out.String(), errs.String()
}

func TestEveryCommandNamesTheFixWithoutAModelList(t *testing.T) {
	for _, args := range [][]string{{"models"}, {"route", "gpt-4o"}, {"use", "openai", "gpt-4o"}} {
		code, _, stderr := cli(t, "", append([]string{args[0], "-state-dir", t.TempDir()}, args[1:]...)...)
		if code != 1 || !strings.Contains(stderr, "run: relay refresh") {
			t.Errorf("%v: exit %d, %q", args, code, stderr)
		}
	}
	code, stdout, _ := cli(t, "", "doctor", "-state-dir", t.TempDir())
	if code != 1 || !strings.Contains(stdout, "fix: relay refresh") {
		t.Errorf("doctor: exit %d, %q", code, stdout)
	}
}

// A list that is there but unusable is a different problem from none.
func TestAnUnusableModelListIsExplained(t *testing.T) {
	dir := stateDir(t)
	list := filepath.Join(dir, "broken.json")
	for text, want := range map[string]string{
		`{"schema_version":"model-catalog/v1","offerings":[{"id":"openrouter:gpt-4o"}]}`: `offering "openrouter:gpt-4o" must be deployment_id:native_model_id`,
		`{"schema_version":`: "unexpected EOF",
	} {
		if err := os.WriteFile(list, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := cli(t, "", "models", "-state-dir", dir, "-catalog", list)
		if code != 1 || !strings.Contains(stderr, list+" is invalid") || !strings.Contains(stderr, want) || !strings.Contains(stderr, "relay refresh") {
			t.Errorf("models: exit %d, %s", code, stderr)
		}
		if _, stdout, _ := cli(t, "", "doctor", "-state-dir", dir, "-catalog", list); !strings.Contains(stdout, want) {
			t.Errorf("doctor: %s", stdout)
		}
	}
}

func TestWrongArgumentsAreUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"use", "openai"}, {"login"}, {"doctor", "extra"}, {"models", "-no-such-flag"}} {
		if code, _, stderr := cli(t, "", args...); code != 2 || stderr == "" {
			t.Errorf("%v: exit %d, %q", args, code, stderr)
		}
	}
	if code, _, _ := cli(t, "", "route", "-h"); code != 0 {
		t.Errorf("route -h: exit %d", code)
	}
}

// A key in the environment is used only when asked for, and doctor says so.
func TestEnvironmentKeysAreOptIn(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", syntheticKey)
	dir := stateDir(t)
	code, stdout, _ := cli(t, "", "doctor", "-state-dir", dir)
	if code != 1 || !strings.Contains(stdout, "OPENAI_API_KEY; pass -env-keys") {
		t.Fatalf("doctor: exit %d\n%s", code, stdout)
	}
	if code, stdout, stderr := cli(t, "", "use", "-state-dir", dir, "openai", "gpt-4o"); code != 0 {
		t.Fatalf("use: exit %d\n%s%s", code, stdout, stderr)
	}
	code, stdout, _ = cli(t, "", "doctor", "-env-keys", "-state-dir", dir)
	if code != 0 || !strings.Contains(stdout, "Ready.") {
		t.Fatalf("doctor -env-keys: exit %d\n%s", code, stdout)
	}
	if strings.Contains(stdout, syntheticKey) {
		t.Fatal("doctor printed the key")
	}
	for _, name := range []string{"model_catalog.json", "provider.json"} {
		if text, _ := os.ReadFile(filepath.Join(dir, name)); bytes.Contains(text, []byte(syntheticKey)) {
			t.Fatalf("%s holds the key", name)
		}
	}
}

func TestRouteAndProvidersAsJSON(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", syntheticKey)
	dir := stateDir(t)
	code, stdout, stderr := cli(t, "", "route", "-env-keys", "-json", "-state-dir", dir, "gpt-4o")
	var decision engine.RouteDecision
	if err := json.Unmarshal([]byte(stdout), &decision); code != 0 || err != nil || decision.Provider != "openai" || len(decision.Candidates) != 1 {
		t.Fatalf("exit %d, %v: %s%s", code, err, stdout, stderr)
	}
	code, stdout, _ = cli(t, "", "providers", "-env-keys", "-json", "-state-dir", dir)
	var gateways []engine.Gateway
	if err := json.Unmarshal([]byte(stdout), &gateways); code != 0 || err != nil {
		t.Fatalf("exit %d, %v", code, err)
	}
	for _, gateway := range gateways {
		if gateway.DeploymentConfigured != (gateway.ID == "openai") {
			t.Errorf("%s configured: %v", gateway.ID, gateway.DeploymentConfigured)
		}
	}
	if _, stdout, _ = cli(t, "", "models", "-state-dir", dir, "openai"); !strings.Contains(stdout, "gpt-4o") {
		t.Errorf("models openai: %s", stdout)
	}
}

func TestPriceDoesNotPrintAnUnknownPriceAsZero(t *testing.T) {
	zero, some := 0.0, 2.5
	for want, value := range map[string]*float64{"unknown": nil, "free": &zero, "2.5": &some} {
		if got := price(value); got != want {
			t.Errorf("price = %q, want %q", got, want)
		}
	}
}

// The local provider's "key" is its address, so the check of it stays here.
func TestLoginReadsTheKeyFromStandardInput(t *testing.T) {
	var asked atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"tiny:latest","object":"model"}],"models":[{"name":"tiny:latest"}]}`))
	}))
	defer provider.Close()
	dir := stateDir(t)
	if code, _, stderr := cli(t, "", "login", "-state-dir", dir, "ollama"); code != 1 || !strings.Contains(stderr, "no key given") {
		t.Fatalf("login without a key: exit %d, %q", code, stderr)
	}
	if code, stdout, stderr := cli(t, provider.URL+"/v1\n", "login", "-state-dir", dir, "ollama"); code != 0 || asked.Load() == 0 {
		t.Fatalf("login: exit %d, provider asked %d times\n%s%s", code, asked.Load(), stdout, stderr)
	}
	if _, stdout, _ := cli(t, "", "providers", "-state-dir", dir); !strings.Contains(stdout, "ollama") || !strings.Contains(stdout, "configured") {
		t.Fatalf("providers after login:\n%s", stdout)
	}
	if code, stdout, stderr := cli(t, "", "use", "-state-dir", dir, "ollama", "tiny:latest"); code != 0 {
		t.Fatalf("use: exit %d\n%s%s", code, stdout, stderr)
	}
	if _, stdout, stderr := cli(t, "", "route", "-state-dir", dir); !strings.Contains(stdout, "never goes to another provider") || !strings.Contains(stdout, "free") {
		t.Fatalf("route: %s%s", stdout, stderr)
	}
	if code, _, stderr := cli(t, "", "logout", "-state-dir", dir, "ollama"); code != 0 {
		t.Fatalf("logout: exit %d, %s", code, stderr)
	}
	if _, err := credentials.DefaultStore().Get(context.Background(), credentials.AccountForEnv("OLLAMA_BASE_URL")); err == nil {
		t.Fatal("logout left the address")
	}
}
