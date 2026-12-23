package core

import (
	"bufio"
	"encoding/json"
	"io"
	"mime"
	"net/http"
)

// CheckStream returns the failure in a successful answer that is no stream. A
// provider that fails before it starts may report it as plain JSON, and what
// else listens at a mistyped address often sends a web page. A stream with a
// wrong content type is still one.
func CheckStream(provider, requestID string, resp *http.Response) error {
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if kind != "application/json" && kind != "text/html" {
		return nil
	}
	body := bufio.NewReader(resp.Body)
	first := firstCharacter(body)
	if first != '{' && first != '<' {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{body, resp.Body}
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	message := "answered with a web page; is this the address of a model provider?"
	if first == '{' {
		var answer struct {
			Error json.RawMessage `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(body, SSEMaxEventBytes)).Decode(&answer)
		if err := InBandError(provider, "stream", requestID, answer.Error); err != nil {
			return err
		}
		message = "answered in one piece, but a stream was asked for"
	}
	return &RelayError{Provider: provider, Op: "stream", StatusCode: http.StatusBadGateway, RequestID: requestID, Message: message}
}

// firstCharacter is the first byte of r that is no white space, which stays in
// r, or 0.
func firstCharacter(r *bufio.Reader) byte {
	for {
		next, err := r.Peek(1)
		if err != nil {
			return 0
		}
		switch next[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = r.Discard(1)
		default:
			return next[0]
		}
	}
}
