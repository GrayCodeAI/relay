package credentials

import (
	"fmt"
	"regexp"
	"strings"
)

// APIKeyRejection explains why a supplied API key string cannot be transmitted
// in outbound HTTP provider headers.
type APIKeyRejection string

const (
	APIKeyRejectionNone              APIKeyRejection = ""
	APIKeyRejectionEmpty             APIKeyRejection = "empty"
	APIKeyRejectionIllegalCharacters APIKeyRejection = "illegalCharacters"
)

var (
	// Printable non-space US-ASCII (0x21..0x7E) safe inside HTTP Authorization headers.
	legalAPIKeyRe   = regexp.MustCompile(`^[\x21-\x7E]+$`)
	credentialRefRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	credentialSegRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// NormalizeAPIKey trims surrounding whitespace and verifies that raw uses only
// HTTP-header-safe printable ASCII without embedded spaces or control runes.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-credentials/api-key.
func NormalizeAPIKey(raw string) (value string, rejection APIKeyRejection, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", APIKeyRejectionEmpty, false
	}
	if !legalAPIKeyRe.MatchString(trimmed) {
		return "", APIKeyRejectionIllegalCharacters, false
	}
	return trimmed, APIKeyRejectionNone, true
}

// IsCredentialRefName reports whether value is a valid POSIX shell env-var
// reference name (e.g. DEEPSEEK_API_KEY).
func IsCredentialRefName(value string) bool {
	return credentialRefRe.MatchString(value)
}

// IsCredentialKeySegment reports whether segment matches lowercase kebab-case
// credential scoping rules (keeping `/` unambiguous).
func IsCredentialKeySegment(segment string) bool {
	return credentialSegRe.MatchString(segment)
}

// FormatCredentialKey builds a validated `<scope>/<id>` credential record address.
func FormatCredentialKey(scope, id string) (string, error) {
	if !IsCredentialKeySegment(scope) {
		return "", fmt.Errorf("credential scope %q must match %s", scope, credentialSegRe.String())
	}
	if !IsCredentialKeySegment(id) {
		return "", fmt.Errorf("credential id %q must match %s", id, credentialSegRe.String())
	}
	return scope + "/" + id, nil
}

// ParseCredentialKey validates and splits a `<scope>/<id>` credential key.
func ParseCredentialKey(key string) (scope, id string, err error) {
	s, i, ok := strings.Cut(key, "/")
	if !ok || strings.Contains(i, "/") {
		return "", "", fmt.Errorf("credential key %q must be <scope>/<id>", key)
	}
	if !IsCredentialKeySegment(s) || !IsCredentialKeySegment(i) {
		return "", "", fmt.Errorf("credential key %q contains invalid segments", key)
	}
	return s, i, nil
}
