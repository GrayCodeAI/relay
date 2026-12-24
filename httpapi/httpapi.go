// Package httpapi exposes Relay's engine facade over HTTP so non-Go hosts
// (Python, TypeScript, any OpenAI-SDK client) can use Relay without
// embedding it. It is the only HTTP surface: engine stays the single
// provider-routing path, and this package only translates.
//
// Supported surface:
//
//	POST /v1/chat/completions  OpenAI-compatible; stream=true emits SSE
//	POST /v1/embeddings        OpenAI-compatible
//	GET  /v1/models            catalog rows as OpenAI model objects
//	GET  /healthz              liveness
//	GET  /ready                engine can generate (catalog loadable)
//
// The handler never reads provider credentials: credentials live in the
// Engine's SecretStore (OS keyring / configured store), exactly as for Go
// hosts. Requests address models by the model id Relay resolves; use
// "model" in the request body. Unknown models are rejected by the engine.
//
// Request parameters the gateway cannot honor are rejected with 400 rather
// than ignored. A stream that fails ends with an SSE "error" event and never
// with a finish_reason or [DONE]; see api/gateway.openapi.yaml.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/engine"
)

// Generator is the subset of engine.Engine this server needs. Declaring it
// here keeps httpapi testable with a fake and avoids importing engine
// internals — the server only ever talks to the host facade.
type Generator interface {
	Generate(ctx context.Context, req engine.GenerateRequest) (*engine.GenerateResponse, error)
	Stream(ctx context.Context, req engine.GenerateRequest) (engine.EventStreamer, error)
	ListModels(ctx context.Context, providerID string, refresh bool) ([]engine.Model, error)
	Embed(ctx context.Context, req engine.EmbeddingRequest) (*engine.EmbeddingResponse, error)
}

// Options configures a Server.
type Options struct {
	// APIKey, when non-empty, requires a bearer token (Authorization:
	// Bearer <key> or x-api-key header) on every /v1/* route. /healthz
	// and /ready stay open for load balancers. A non-empty APIKey must
	// not be used with a non-loopback listen address without TLS.
	APIKey string
	// MaxBodyBytes caps a request body; larger requests get 413. Zero means
	// DefaultMaxBodyBytes.
	MaxBodyBytes int64
}

// DefaultMaxBodyBytes is the request body cap when Options sets none. It
// leaves room for inline base64 images.
const DefaultMaxBodyBytes = 32 << 20

// Server is an http.Handler wrapping a Relay Generator.
type Server struct {
	gen          Generator
	apiKey       string
	maxBodyBytes int64
}

// New returns a Server backed by gen with no authentication. Prefer
// NewWithOptions for any network-exposed deployment.
func New(gen Generator) *Server { return NewWithOptions(gen, Options{}) }

// NewWithOptions returns a Server backed by gen with the given options.
func NewWithOptions(gen Generator, opts Options) *Server {
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	return &Server{gen: gen, apiKey: opts.APIKey, maxBodyBytes: maxBody}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/v1/") && !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, apiError{
			Type: "authentication_error", Code: "invalid_api_key", Message: "missing or invalid API key",
		})
		return
	}
	var method string
	var handler http.HandlerFunc
	switch r.URL.Path {
	case "/healthz":
		method, handler = http.MethodGet, s.handleHealth
	case "/ready":
		method, handler = http.MethodGet, s.handleReady
	case "/v1/models":
		method, handler = http.MethodGet, s.handleModels
	case "/v1/chat/completions":
		method, handler = http.MethodPost, s.handleChat
	case "/v1/embeddings":
		method, handler = http.MethodPost, s.handleEmbeddings
	default:
		writeError(w, http.StatusNotFound, apiError{Type: "not_found", Message: "not found"})
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, apiError{
			Type: "invalid_request_error", Message: r.URL.Path + " requires " + method,
		})
		return
	}
	handler(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readJSON decodes the request body into v. It answers the request itself and
// returns false when the body is oversized or malformed.
func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, apiError{
				Type: "invalid_request_error", Code: "request_too_large", Message: "request body is too large",
			})
			return false
		}
		writeError(w, http.StatusBadRequest, invalidRequest("could not read request body"))
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeError(w, http.StatusBadRequest, invalidRequest("invalid JSON: "+err.Error()))
		return false
	}
	return true
}

// authorized reports whether the request carries the configured API key.
// When no key is configured every request passes.
func (s *Server) authorized(r *http.Request) bool {
	if s.apiKey == "" {
		return true
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.Header.Get("x-api-key")
	}
	// Constant-time comparison to avoid timing oracles on the key.
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.apiKey)) == 1
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	_, err := s.gen.ListModels(ctx, "", false)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, apiError{Type: "api_error", Code: "relay_not_ready", Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.gen.ListModels(ctx, r.URL.Query().Get("provider"), false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	out := make([]modelObject, 0, len(models))
	for _, m := range models {
		out = append(out, modelObject{ID: m.ID, Object: "model", OwnedBy: m.ProviderID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

// --- embeddings -----------------------------------------------------------

type embeddingRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"` // string or []string
	EncodingFormat string          `json:"encoding_format"`
	Dimensions     *int            `json:"dimensions"`
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	var req embeddingRequest
	if !s.readJSON(w, r, &req) {
		return
	}
	inputs, err := parseEmbeddingInput(req.Input)
	if err != nil {
		writeError(w, http.StatusBadRequest, invalidRequest(err.Error()))
		return
	}
	if req.Dimensions != nil {
		writeError(w, http.StatusBadRequest, unsupported("dimensions"))
		return
	}
	// The official OpenAI clients ask for base64 unless told otherwise, and
	// the JavaScript one decodes the answer without checking its type.
	var render func([]float32) any
	switch req.EncodingFormat {
	case "", "float":
		render = func(vector []float32) any { return vector }
	case "base64":
		render = func(vector []float32) any { return encodeVector(vector) }
	default:
		writeError(w, http.StatusBadRequest, invalidRequest(`encoding_format must be "float" or "base64"`))
		return
	}
	resp, err := s.gen.Embed(r.Context(), engine.EmbeddingRequest{Model: req.Model, Input: inputs})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	data := make([]map[string]any, 0, len(resp.Embeddings))
	for i, vector := range resp.Embeddings {
		data = append(data, map[string]any{
			"object":    "embedding",
			"index":     i,
			"embedding": render(vector),
		})
	}
	out := map[string]any{"object": "list", "model": resp.Model, "data": data}
	// Absent usage means the provider reported none; zeros would claim the
	// call was free.
	if resp.Usage != nil {
		out["usage"] = map[string]any{"prompt_tokens": resp.Usage.PromptTokens, "total_tokens": resp.Usage.TotalTokens}
	}
	writeJSON(w, http.StatusOK, out)
}

// encodeVector renders a vector as base64 little-endian float32s.
func encodeVector(vector []float32) string {
	raw := make([]byte, 0, 4*len(vector))
	for _, value := range vector {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(value))
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func parseEmbeddingInput(raw json.RawMessage) ([]string, error) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil, errors.New("input is required")
		}
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil || len(many) == 0 {
		return nil, errors.New("input must be a non-empty string or array of strings")
	}
	return many, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
