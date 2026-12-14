package relay

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// MissingFieldReason indicates why a scalar host environment attribute was omitted.
type MissingFieldReason string

const (
	MissingUnavailable MissingFieldReason = "unavailable"
	MissingTimeout     MissingFieldReason = "timeout"
)

// HostEnvironmentAttributes holds non-secret scalar host facts shared across
// telemetry consumers without exposing credentials, paths, or usernames.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-host-environment.
type HostEnvironmentAttributes struct {
	OSName        string                        `json:"os_name"`
	OSVersion     string                        `json:"os_version,omitempty"`
	AppArch       string                        `json:"app_arch"`
	CPULogicalCnt int                           `json:"cpu_logical_count,omitempty"`
	MissingFields map[string]MissingFieldReason `json:"missing_fields,omitempty"`
}

func canonicalOSName(goos string) string {
	switch goos {
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	default:
		return goos
	}
}

// CollectHostEnvironment collects bounded scalar host telemetry facts without
// leaking raw OS command output on failure.
func CollectHostEnvironment(ctx context.Context) HostEnvironmentAttributes {
	attrs := HostEnvironmentAttributes{
		OSName:        canonicalOSName(runtime.GOOS),
		AppArch:       runtime.GOARCH,
		CPULogicalCnt: runtime.NumCPU(),
		MissingFields: make(map[string]MissingFieldReason),
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if runtime.GOOS != "windows" {
		out, err := exec.CommandContext(qCtx, "uname", "-sr").Output() // #nosec G204 -- fixed kernel release probe
		if err != nil {
			if qCtx.Err() != nil {
				attrs.MissingFields["os_version"] = MissingTimeout
			} else {
				attrs.MissingFields["os_version"] = MissingUnavailable
			}
		} else if rel := strings.TrimSpace(string(out)); rel != "" {
			attrs.OSVersion = rel
		} else {
			attrs.MissingFields["os_version"] = MissingUnavailable
		}
	}
	return attrs
}

// ShellProbeResult summarizes parsed shell implementation identity and version.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-telemetry/otel probe.
type ShellProbeResult struct {
	ShellImpl    string `json:"shell_impl,omitempty"`
	ShellVersion string `json:"shell_version,omitempty"`
}

var (
	gnuBashRe = regexp.MustCompile(`(?m)^GNU bash, version (\d+(?:\.\d+){1,2})`)
	busyboxRe = regexp.MustCompile(`BusyBox v(\d+(?:\.\d+){1,2})`)
	zshRe     = regexp.MustCompile(`(?m)^zsh\s+(\d+(?:\.\d+){1,2})`)
	fishRe    = regexp.MustCompile(`(?m)^fish, version (\d+(?:\.\d+){1,2})`)
	mkshRe    = regexp.MustCompile(`(?m)^mksh.*MIRBSD KSH (R\d+)`)
	pwshRe    = regexp.MustCompile(`(?m)^v?(\d+(?:\.\d+){1,3})\s*$`)
)

// ImplementationFromExecutable classifies a shell implementation from executable path.
func ImplementationFromExecutable(executable string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(executable, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	switch base {
	case "bash":
		return "gnu-bash"
	case "zsh":
		return "zsh"
	case "dash":
		return "dash"
	case "ash", "busybox":
		return "busybox-ash"
	case "fish":
		return "fish"
	case "mksh":
		return "mksh"
	default:
		return ""
	}
}

// ParseShellProbeOutput extracts normalized shell implementation and version facts.
func ParseShellProbeOutput(output string) ShellProbeResult {
	if m := gnuBashRe.FindStringSubmatch(output); len(m) == 2 {
		return ShellProbeResult{ShellImpl: "gnu-bash", ShellVersion: m[1]}
	}
	if m := busyboxRe.FindStringSubmatch(output); len(m) == 2 {
		return ShellProbeResult{ShellImpl: "busybox-ash", ShellVersion: m[1]}
	}
	if m := zshRe.FindStringSubmatch(output); len(m) == 2 {
		return ShellProbeResult{ShellImpl: "zsh", ShellVersion: m[1]}
	}
	if m := fishRe.FindStringSubmatch(output); len(m) == 2 {
		return ShellProbeResult{ShellImpl: "fish", ShellVersion: m[1]}
	}
	if m := mkshRe.FindStringSubmatch(output); len(m) == 2 {
		return ShellProbeResult{ShellImpl: "mksh", ShellVersion: m[1]}
	}
	if m := pwshRe.FindStringSubmatch(output); len(m) == 2 {
		major, _, _ := strings.Cut(m[1], ".")
		impl := "other"
		if major == "5" || major == "6" || major == "7" {
			impl = "pwsh-" + major
		}
		return ShellProbeResult{ShellImpl: impl, ShellVersion: m[1]}
	}
	return ShellProbeResult{}
}

type shellProbeCacheEntry struct {
	resolved bool
	result   ShellProbeResult
	retryAt  time.Time
}

// ExecutionEnvironmentCache memoizes bounded shell probe results with failure
// cooldown so telemetry reads stay non-blocking.
type ExecutionEnvironmentCache struct {
	mu            sync.Mutex
	retryCooldown time.Duration
	entries       map[string]shellProbeCacheEntry
}

// NewExecutionEnvironmentCache creates a cache with cooldown between failed probe retries.
func NewExecutionEnvironmentCache(retryCooldown time.Duration) *ExecutionEnvironmentCache {
	if retryCooldown <= 0 {
		retryCooldown = 30 * time.Second
	}
	return &ExecutionEnvironmentCache{
		retryCooldown: retryCooldown,
		entries:       make(map[string]shellProbeCacheEntry),
	}
}

// Probe returns cached shell metadata or invokes probeFn when expired/absent.
func (c *ExecutionEnvironmentCache) Probe(ctx context.Context, dialect, executable string, now time.Time, probeFn func(ctx context.Context, executable string) (string, error)) ShellProbeResult {
	key := dialect + "\x00" + executable
	c.mu.Lock()
	if ent, ok := c.entries[key]; ok {
		if ent.resolved || now.Before(ent.retryAt) {
			c.mu.Unlock()
			return ent.result
		}
	}
	c.mu.Unlock()

	out, err := probeFn(ctx, executable)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.entries[key] = shellProbeCacheEntry{retryAt: now.Add(c.retryCooldown)}
		return ShellProbeResult{}
	}
	res := ParseShellProbeOutput(out)
	if res.ShellImpl == "" {
		res.ShellImpl = ImplementationFromExecutable(executable)
	}
	c.entries[key] = shellProbeCacheEntry{resolved: true, result: res}
	return res
}
