package engine

import (
	"context"
	"fmt"

	"github.com/GrayCodeAI/relay/provider/core"
)

// EmbeddingRequest is the provider-neutral embedding request accepted by
// Engine.Embed. Model may be empty, in which case selection picks the
// first embedding-capable route; when set it must resolve to a transport
// that implements core.Embedder.
type EmbeddingRequest struct {
	Model string
	Input []string
	// Params carries provider-specific extras (e.g. dimensions) forwarded
	// by the adapter as top-level fields.
	Params map[string]string
}

// EmbeddingResponse is the normalized embedding result.
type EmbeddingResponse struct {
	Embeddings [][]float32
	Model      string
	Usage      *Usage
}

// Embed creates embeddings through Relay's resolved transport. The route
// is resolved from Model (PreferredModelID); the transport must support
// core.Embedder — chat-only transports return an error rather than a
// partial result.
func (e *Engine) Embed(ctx context.Context, req EmbeddingRequest) (*EmbeddingResponse, error) {
	ctx = nonNilContext(ctx)
	if len(req.Input) == 0 {
		return nil, fmt.Errorf("relay engine: embedding input is required")
	}
	route, err := e.resolveSelection(ctx, SelectionRequest{
		Preference: Preference{PreferredModelID: req.Model},
	})
	if err != nil {
		return nil, err
	}
	provider, err := e.resolveTransport(ctx, route)
	if err != nil {
		return nil, classifyRequest(ctx, "resolve_transport", route, err)
	}
	embedder, ok := provider.(core.Embedder)
	if !ok {
		return nil, fmt.Errorf("relay engine: provider %q does not support embeddings", route.Provider)
	}
	resp, err := embedder.CreateEmbedding(ctx, core.EmbeddingRequest{
		Model:  route.Model,
		Input:  req.Input,
		Params: req.Params,
	})
	if err != nil {
		return nil, classifyRequest(ctx, "embed", route, err)
	}
	return &EmbeddingResponse{
		Embeddings: resp.Embeddings,
		Model:      resp.Model,
		Usage:      resp.Usage,
	}, nil
}
