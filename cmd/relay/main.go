// Command relay serves Relay's engine facade over HTTP so non-Go hosts can
// use Relay's provider routing without embedding it. Credentials stay in
// Relay's configured secret store; the server never takes API keys on the
// wire — the engine resolves providers from its catalog/config, exactly as
// for Go hosts.
//
// Usage:
//
//	relay serve [-addr :8787] [-state-dir DIR] [-catalog PATH]
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GrayCodeAI/relay/engine"
	"github.com/GrayCodeAI/relay/httpapi"
)

func main() {
	addr := flag.String("addr", ":8787", "HTTP listen address")
	stateDir := flag.String("state-dir", "", "state directory for catalog/provider config (default: Relay's host-neutral default)")
	catalogPath := flag.String("catalog", "", "catalog cache path (default: derived from state-dir / Relay default)")
	apiKey := flag.String("api-key", os.Getenv("RELAY_API_KEY"), "API key required for /v1/* routes (default: $RELAY_API_KEY; empty = open)")
	flag.Parse()

	eng, err := engine.New(engine.Options{StateDir: *stateDir, CatalogPath: *catalogPath})
	if err != nil {
		log.Fatalf("relay: engine: %v", err)
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.NewWithOptions(eng, httpapi.Options{APIKey: *apiKey}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("relay: serve: %v", err)
		}
	}()
	log.Printf("relay listening on %s", *addr)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
