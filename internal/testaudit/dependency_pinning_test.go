package testaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// CI dependency pinning invariants: every tool that CI downloads must be
// pinned so a compromised registry or module proxy cannot inject code into
// the pipeline. OpenSSF Scorecard's Pinned-Dependencies check enforces the
// same rules on the default branch; these tests keep PRs from regressing
// them before Scorecard runs.

// `go install pkg` with no @version resolves from the branch head of the
// module proxy and is not reproducible.
var unpinnedGoInstall = regexp.MustCompile(`\bgo\s+(?:install|get)\s+([\w./~@-]+)`)

// `npm install <pkg>` without a lockfile installs whatever the registry
// serves today; only `npm ci` against a committed package-lock.json is
// reproducible (npm ci verifies the integrity hashes).
var unpinnedNpmInstall = regexp.MustCompile(`\bnpm\s+(?:install|i)(?:\s|$)`)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root (go.mod)")
		}
		dir = parent
	}
}

// workflowRunScripts returns the shell body of every `run:` step in every
// workflow. A step body is the `run:` line plus following lines indented
// deeper than the `run:` key, which is enough to catch package installs
// without pulling a YAML parser into the module graph.
func workflowRunScripts(t *testing.T) map[string][]string {
	t.Helper()
	dir := filepath.Join(repoRoot(t), ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list workflows: %v", err)
	}
	scripts := map[string][]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read workflow %s: %v", e.Name(), err)
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			// Steps are list items: `- run: ...`.
			if strings.HasPrefix(trimmed, "- ") {
				trimmed = strings.TrimSpace(trimmed[2:])
			}
			if !strings.HasPrefix(trimmed, "run:") {
				continue
			}
			indent := len(line) - len(strings.TrimLeft(line, " "))
			body := []string{strings.TrimSpace(strings.TrimPrefix(trimmed, "run:"))}
			for j := i + 1; j < len(lines); j++ {
				next := lines[j]
				if strings.TrimSpace(next) == "" {
					continue
				}
				nextIndent := len(next) - len(strings.TrimLeft(next, " "))
				if nextIndent <= indent {
					break
				}
				body = append(body, strings.TrimSpace(next))
			}
			scripts[e.Name()] = append(scripts[e.Name()], strings.Join(body, "\n"))
		}
	}
	return scripts
}

func TestWorkflowGoInstallsAreVersionPinned(t *testing.T) {
	for name, scripts := range workflowRunScripts(t) {
		for _, script := range scripts {
			for _, line := range strings.Split(script, "\n") {
				m := unpinnedGoInstall.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				// `go install ./...`, `go get module@v1.2.3` and local paths
				// are fine; only bare module paths are not.
				pkg := m[1]
				if strings.HasPrefix(pkg, ".") || strings.Contains(pkg, "@") {
					continue
				}
				if !strings.Contains(strings.SplitN(pkg, "/", 2)[0], ".") {
					continue
				}
				t.Errorf("%s: `go get/install %s` is not version-pinned; add @vX.Y.Z", name, pkg)
			}
		}
	}
}

func TestWorkflowNpmInstallsUseLockfile(t *testing.T) {
	for name, scripts := range workflowRunScripts(t) {
		for _, script := range scripts {
			if unpinnedNpmInstall.MatchString(script) && !strings.Contains(script, "npm ci") {
				t.Errorf("%s: npm install step is not lockfile-based; use `npm ci` against .github/ci-tools/package-lock.json", name)
			}
		}
	}
}

func TestCiToolsLockfileIsCommitted(t *testing.T) {
	root := repoRoot(t)
	lock, err := os.ReadFile(filepath.Join(root, ".github", "ci-tools", "package-lock.json"))
	if err != nil {
		t.Fatalf("read .github/ci-tools/package-lock.json: %v", err)
	}
	if !strings.Contains(string(lock), "\"integrity\"") {
		t.Error("package-lock.json has no integrity hashes; regenerate it with npm install --package-lock-only")
	}
	manifest, err := os.ReadFile(filepath.Join(root, ".github", "ci-tools", "package.json"))
	if err != nil {
		t.Fatalf("read .github/ci-tools/package.json: %v", err)
	}
	if !strings.Contains(string(manifest), "markdownlint-cli2") {
		t.Error(".github/ci-tools/package.json is missing markdownlint-cli2; the markdown job runs it from there")
	}
}
