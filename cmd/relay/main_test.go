package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// "relay serve -api-key K" once ignored every flag after "serve" and served
// all interfaces without authentication.
func TestServeHonorsItsFlags(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stderr lockedBuffer
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"serve", "-addr", "127.0.0.1:0", "-api-key", "synthetic-key", "-state-dir", t.TempDir()}, "", io.Discard, &stderr)
	}()
	listening := regexp.MustCompile(`listening on (127\.0\.0\.1:\d+)`)
	var base string
	for deadline := time.Now().Add(10 * time.Second); base == ""; time.Sleep(5 * time.Millisecond) {
		if m := listening.FindStringSubmatch(stderr.String()); m != nil {
			base = "http://" + m[1]
		} else if time.Now().After(deadline) {
			t.Fatalf("never listened: %s", stderr.String())
		}
	}
	for key, want := range map[string]int{"": http.StatusUnauthorized, "synthetic-key": http.StatusNotFound} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/no-such-route", nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("key %q: status = %d, want %d", key, resp.StatusCode, want)
		}
	}
	cancel()
	if code := <-exit; code != 0 {
		t.Errorf("exit code = %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "synthetic-key") {
		t.Error("the log contains the API key")
	}
}

func TestServeRefusesAnOpenNetworkAddress(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		envKey string
		ok     bool
	}{
		{nil, "", true},
		{[]string{"-addr", "localhost:1"}, "", true},
		{[]string{"-addr", "[::1]:1"}, "", true},
		{[]string{"-addr", ":8787"}, "", false},
		{[]string{"-addr", "0.0.0.0:8787"}, "", false},
		{[]string{"-addr", "192.0.2.1:8787"}, "", false},
		{[]string{"-addr", ":8787"}, "k", true},
		{[]string{"-addr", ":8787", "-api-key", "k"}, "", true},
		{[]string{"-addr", ":8787", "-allow-unauthenticated"}, "", true},
		{[]string{"extra"}, "", false},
	} {
		if _, err := parseServe(tc.args, tc.envKey, io.Discard); (err == nil) != tc.ok {
			t.Errorf("%v (env key %q): err = %v, want ok %v", tc.args, tc.envKey, err, tc.ok)
		}
	}
}

func TestCommands(t *testing.T) {
	var out bytes.Buffer
	if code := run(t.Context(), []string{"version"}, "", &out, io.Discard); code != 0 || strings.TrimSpace(out.String()) == "" {
		t.Errorf("version: code = %d, output = %q", code, out.String())
	}
	var flagOut bytes.Buffer
	if code := run(t.Context(), []string{"--version"}, "", &flagOut, io.Discard); code != 0 || flagOut.String() != out.String() {
		t.Errorf("--version: code = %d, output = %q", code, flagOut.String())
	}
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"sevre"}, "", io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "unknown command") {
		t.Errorf("typo: code = %d, stderr = %q", code, stderr.String())
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"serve", "-h"}, "canary-key", io.Discard, &stderr); code != 0 || strings.Contains(stderr.String(), "canary-key") {
		t.Errorf("help: code = %d, stderr = %q", code, stderr.String())
	}
}
