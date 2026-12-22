package engine

import (
	"context"
	"fmt"

	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/runtime"
)

// SupportsNativeCompaction reports whether the selection and configured
// credential store support native compaction. A private provider never does:
// its conversations must not go to the company that made the model.
func (e *Engine) SupportsNativeCompaction(ctx context.Context, provider, model string) bool {
	if e.isPrivateProvider(provider) {
		return false
	}
	return runtime.SupportsNativeCompactionWithStore(nonNilContext(ctx), provider, model, e.secretStore)
}

// CompactNative performs provider-native compaction and returns a normalized
// summary. Conversation mutation remains the host's responsibility.
func (e *Engine) CompactNative(ctx context.Context, req NativeCompactionRequest) (string, error) {
	if e.isPrivateProvider(req.Provider) {
		return "", &Error{
			Code: ErrorCapabilityMismatch, Operation: "native_compaction", Provider: req.Provider, Model: req.Model,
			Message: fmt.Sprintf("relay engine: private provider %q has no native compaction", req.Provider),
		}
	}
	cfg, err := e.loadProviderConfigStrict()
	if err != nil {
		return "", &Error{Code: ErrorInternal, Operation: "native_compaction", Provider: req.Provider, Model: req.Model, Message: err.Error(), Cause: err}
	}
	result, err := runtime.CompactNativeConversationWithStore(nonNilContext(ctx), runtime.NativeCompactionOpts{
		Provider: req.Provider, Model: req.Model, Messages: toClientMessages(req.Messages),
		ContextWindow: req.ContextWindow, ThresholdPct: req.ThresholdPct, MaxOutputTokens: req.MaxOutputTokens,
		BaseURL: config.DiscoveryCredentialsFromState(nil, cfg).Env()["ANTHROPIC_BASE_URL"],
	}, e.secretStore)
	if err != nil {
		return "", classify("native_compaction", Route{Provider: req.Provider, Model: req.Model}, err)
	}
	return result.Summary, nil
}
