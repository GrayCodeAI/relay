package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/provider/core"
)

type embeddingProvider struct {
	contractProvider
	embedReq  core.EmbeddingRequest
	embedResp *core.EmbeddingResponse
}

func (p *embeddingProvider) CreateEmbedding(_ context.Context, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	p.embedReq = req
	if p.embedResp != nil {
		return p.embedResp, nil
	}
	return &core.EmbeddingResponse{
		Model:      req.Model,
		Embeddings: [][]float32{{0.1, 0.2, 0.3}, {0.4, 0.5, 0.6}},
		Usage:      &core.RelayUsage{PromptTokens: 7, TotalTokens: 7},
	}, nil
}

func TestEmbedViaResolvedTransport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cat := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &cat); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{StateDir: dir, SecretStore: &credentials.MapStore{}})
	if err != nil {
		t.Fatal(err)
	}
	modelID := firstCatalogModelID(cat)
	if modelID == "" {
		t.Fatal("seed catalog has no model")
	}
	if err := eng.SetSelection(ctx, "", modelID); err != nil {
		t.Fatal(err)
	}
	mock := &embeddingProvider{}
	eng.resolveTransport = func(context.Context, Route) (core.Provider, error) { return mock, nil }

	resp, err := eng.Embed(ctx, EmbeddingRequest{Model: modelID, Input: []string{"hello", "world"}, Params: map[string]string{"dimensions": "3"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Embeddings) != 2 || resp.Embeddings[0][0] != 0.1 || resp.Model != modelID {
		t.Fatalf("embeddings = %+v", resp)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 7 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	if len(mock.embedReq.Input) != 2 || mock.embedReq.Params["dimensions"] != "3" {
		t.Fatalf("provider saw request %+v", mock.embedReq)
	}
}

func TestEmbedRejectsEmptyInput(t *testing.T) {
	eng, err := New(Options{StateDir: t.TempDir(), SecretStore: &credentials.MapStore{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Embed(context.Background(), EmbeddingRequest{Model: "x"}); err == nil {
		t.Fatal("expected error for empty input")
	}
}

func TestEmbedRejectsChatOnlyTransport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cat := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &cat); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{StateDir: dir, SecretStore: &credentials.MapStore{}})
	if err != nil {
		t.Fatal(err)
	}
	modelID := firstCatalogModelID(cat)
	if modelID == "" {
		t.Fatal("seed catalog has no model")
	}
	if err := eng.SetSelection(ctx, "", modelID); err != nil {
		t.Fatal(err)
	}
	// contractProvider implements Chat/StreamChat but not Embedder.
	eng.resolveTransport = func(context.Context, Route) (core.Provider, error) { return &contractProvider{}, nil }
	if _, err := eng.Embed(ctx, EmbeddingRequest{Model: modelID, Input: []string{"x"}}); err == nil {
		t.Fatal("expected error for chat-only transport")
	}
}
