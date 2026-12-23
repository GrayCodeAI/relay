package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// StreamClient is client for answers that are streamed. http.Client's timeout
// covers a whole exchange with its body, so it would cut a long answer however
// steadily it arrives. Here it limits silence: how long the answer may take to
// begin, and then each wait for more of it.
func StreamClient(client *http.Client) *http.Client {
	if client.Timeout <= 0 {
		return client
	}
	stream := *client
	stream.Timeout = 0
	stream.Transport = &silenceTransport{base: client.Transport, limit: client.Timeout}
	return &stream
}

// silenceError is the failure of a provider that sent nothing for too long.
type silenceError struct{ limit time.Duration }

func (e *silenceError) Error() string {
	return fmt.Sprintf("timeout: the provider sent nothing for %s", e.limit)
}

// Timeout and Temporary make it a net.Error.
func (e *silenceError) Timeout() bool   { return true }
func (e *silenceError) Temporary() bool { return true }

type silenceTransport struct {
	base  http.RoundTripper
	limit time.Duration
}

func (t *silenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	body := &silenceBody{ctx: ctx, cancel: cancel, limit: t.limit}
	body.timer = time.AfterFunc(t.limit, func() { cancel(&silenceError{t.limit}) })
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req.WithContext(ctx))
	body.timer.Stop()
	if err != nil {
		err = body.reason(err)
		cancel(nil)
		return nil, err
	}
	body.ReadCloser = resp.Body
	resp.Body = body
	return resp, nil
}

// silenceBody limits how long one read waits. The time its reader takes in
// between is not the provider's.
type silenceBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	limit  time.Duration
}

func (b *silenceBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.limit)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	return n, b.reason(err)
}

func (b *silenceBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// reason is the silence that caused err, if it did.
func (b *silenceBody) reason(err error) error {
	var silence *silenceError
	if err != nil && !errors.Is(err, io.EOF) && errors.As(context.Cause(b.ctx), &silence) {
		return silence
	}
	return err
}
