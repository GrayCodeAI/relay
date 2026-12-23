package adapters

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/GrayCodeAI/relay/provider/core"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, payload any) *http.Response {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func jsonDecodeRequest(req *http.Request, value any) error {
	if req.Body == nil {
		return nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, value)
}

type blockingReadCloser struct {
	started    chan struct{}
	closed     chan struct{}
	startOnce  sync.Once
	closeCount atomic.Int32
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{started: make(chan struct{}), closed: make(chan struct{})}
}

func (r *blockingReadCloser) Read([]byte) (int, error) {
	r.startOnce.Do(func() { close(r.started) })
	<-r.closed
	return 0, io.EOF
}

func (r *blockingReadCloser) Close() error {
	if r.closeCount.Add(1) == 1 {
		close(r.closed)
	}
	return nil
}

// anthropicClients builds every client that speaks the Messages API.
func anthropicClients() map[string]func(*http.Client) core.Provider {
	return map[string]func(*http.Client) core.Provider{
		"anthropic": func(h *http.Client) core.Provider {
			c := NewAnthropicClient("key", "https://provider.test")
			c.SetHTTPClient(h)
			return c
		},
		"bedrock": func(h *http.Client) core.Provider {
			c := NewBedrockClient("id", "secret", "", "us-east-1")
			c.SetHTTPClient(h)
			return c
		},
		"vertex": func(h *http.Client) core.Provider {
			c := NewVertexClient("project", "us-east5", "token")
			c.SetHTTPClient(h)
			return c
		},
	}
}

// anthropicStream encodes the events of a Messages API stream for a client.
func anthropicStream(client string, events []string) (body []byte) {
	for _, event := range events {
		if client == "bedrock" {
			body = append(body, buildEventStreamFrame(event)...)
		} else {
			body = append(body, "data: "+event+"\n\n"...)
		}
	}
	return body
}
