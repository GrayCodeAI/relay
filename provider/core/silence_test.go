package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// slowProvider answers after wait with pieces of text, each a pause later, and
// then says nothing more if it hangs.
type slowProvider struct {
	wait, pause time.Duration
	pieces      int
	hangs       bool
	asked       int
}

func (p *slowProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.asked++
	select {
	case <-time.After(p.wait):
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	read, write := io.Pipe()
	context.AfterFunc(req.Context(), func() { _ = write.CloseWithError(context.Canceled) })
	go func() {
		for range p.pieces {
			time.Sleep(p.pause)
			if _, err := io.WriteString(write, "x"); err != nil {
				return
			}
		}
		if !p.hangs {
			_ = write.Close()
		}
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: read, Request: req}, nil
}

func (p *slowProvider) stream(t *testing.T) (*http.Response, error) {
	t.Helper()
	return p.ask(t, StreamClient)
}

func (p *slowProvider) ask(t *testing.T, kind func(*http.Client) *http.Client) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://provider.invalid/v1/chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := kind(&http.Client{Transport: p, Timeout: DefaultTimeout})
	return DoWithRetry(t.Context(), client, req, DefaultRetryConfig(), slog.New(slog.DiscardHandler))
}

func isTimeout(err error) bool {
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// A local model on a small computer writes for longer than any limit on the
// whole answer.
func TestStreamClientLetsASteadyAnswerTakeItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resp, err := (&slowProvider{wait: 9 * time.Minute, pause: 9 * time.Minute, pieces: 20}).stream(t)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if text, err := io.ReadAll(resp.Body); len(text) != 20 || err != nil {
			t.Fatalf("read %d of 20 pieces: %v", len(text), err)
		}
	})
}

func TestStreamClientEndsSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resp, err := (&slowProvider{pause: time.Second, pieces: 3, hangs: true}).stream(t)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		start := time.Now()
		text, err := io.ReadAll(resp.Body)
		if len(text) != 3 || !isTimeout(err) {
			t.Fatalf("read %q: %v", text, err)
		}
		if kind, _ := inferStreamErrorKind(err.Error()); kind != "timeout" {
			t.Errorf("%q is taken for %q", err, kind)
		}
		if took := time.Since(start); took != 3*time.Second+DefaultTimeout {
			t.Errorf("noticed after %s", took)
		}
	})
}

// The pause of a reader, such as a full queue, is not the provider's silence.
func TestStreamClientIgnoresASlowReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resp, err := (&slowProvider{pause: time.Second, pieces: 3}).stream(t)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		time.Sleep(2 * DefaultTimeout)
		if text, err := io.ReadAll(resp.Body); len(text) != 3 || err != nil {
			t.Fatalf("read %q: %v", text, err)
		}
	})
}

// A provider that let the whole limit pass is not asked again and again: the
// caller would wait many times as long as the limit says.
func TestDoWithRetryDoesNotRepeatATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		whole := func(client *http.Client) *http.Client { return client }
		for name, kind := range map[string]func(*http.Client) *http.Client{"streamed": StreamClient, "whole": whole} {
			silent := &slowProvider{wait: time.Hour}
			start := time.Now()
			if resp, err := silent.ask(t, kind); !isTimeout(err) {
				t.Errorf("%s: %v, %v", name, resp, err)
			}
			if took := time.Since(start); silent.asked != 1 || took != DefaultTimeout {
				t.Errorf("%s: asked %d times in %s", name, silent.asked, took)
			}
		}
	})
}
