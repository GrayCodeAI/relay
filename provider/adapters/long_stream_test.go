package adapters

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
)

// steadyProvider sends a byte of its answer every nine minutes.
type steadyProvider struct{ sent int }

func (p *steadyProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	read, write := io.Pipe()
	context.AfterFunc(req.Context(), func() { _ = write.CloseWithError(context.Canceled) })
	go func() {
		for range 5 {
			select {
			case <-time.After(9 * time.Minute):
			case <-req.Context().Done():
				return
			}
			if _, err := io.WriteString(write, " "); err != nil {
				return
			}
			p.sent++
		}
		_ = write.Close()
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: read, Request: req}, nil
}

// The limit of a client is for silence, whatever the provider's format.
func TestStreamsOutlastTheTimeLimitOfAClient(t *testing.T) {
	for _, name := range adapterNames {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &steadyProvider{}
				stream, err := adapterWith(name, &http.Client{Transport: provider, Timeout: core.DefaultTimeout}).StreamChat(
					t.Context(), []core.RelayMessage{{Role: "user", Content: "hi"}}, core.ChatOptions{Model: "m", MaxTokens: 10})
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				for event := range stream.Events {
					_ = event
				}
				if provider.sent != 5 {
					t.Errorf("the stream was cut after %d of 5 parts", provider.sent)
				}
			})
		})
	}
}
