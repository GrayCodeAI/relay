// Command relay serves Relay's engine facade over HTTP so non-Go hosts can
// use Relay's provider routing without embedding it. Provider credentials
// stay in Relay's configured secret store; the server never takes them on the
// wire — the engine resolves providers from its catalog/config, exactly as
// for Go hosts.
//
// Usage:
//
//	relay serve [-addr 127.0.0.1:8787] [-api-key KEY] [-state-dir DIR] [-catalog PATH] [-env-keys]
//	relay help
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/GrayCodeAI/relay"
	"github.com/GrayCodeAI/relay/httpapi"
)

const usage = `relay is a model gateway with an OpenAI-compatible HTTP API.

Usage:
  relay serve                 serve the gateway

Set up:
  relay refresh [PROVIDER]    fetch the model list
  relay login PROVIDER        save a provider key, read from standard input
  relay logout PROVIDER       remove it
  relay use PROVIDER MODEL    choose where requests go by default

Look:
  relay doctor                check whether requests can be served
  relay providers             list the providers and which are configured
  relay models [PROVIDER]     list the models and their prices
  relay route [MODEL]         show where a request would go, and why
  relay version               print the version

relay COMMAND -h lists a command's flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv("RELAY_API_KEY"), os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, envKey string, stdin io.Reader, stdout, stderr io.Writer) int {
	command := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	switch command {
	case "serve":
		return serve(ctx, args, envKey, stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, relay.Version)
		return 0
	case "help":
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	default:
		if once, ok := commands[command]; ok {
			return once.execute(ctx, command, args, stdin, stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "relay: unknown command %q\n\n%s", command, usage)
		return 2
	}
}

type serveConfig struct {
	commonFlags
	addr     string
	apiKey   string
	insecure bool
}

func parseServe(args []string, envKey string, stderr io.Writer) (serveConfig, error) {
	var cfg serveConfig
	flags := flag.NewFlagSet("relay serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&cfg.addr, "addr", "127.0.0.1:8787", "HTTP listen address")
	cfg.register(flags)
	// The environment's key is applied after parsing so that -h never prints it.
	flags.StringVar(&cfg.apiKey, "api-key", "", "API key required for /v1/* routes (default: $RELAY_API_KEY)")
	flags.BoolVar(&cfg.insecure, "allow-unauthenticated", false, "serve a non-loopback address without an API key")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	fail := func(err error) (serveConfig, error) {
		_, _ = fmt.Fprintf(stderr, "relay: %v\n", err)
		return cfg, err
	}
	if flags.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	}
	if cfg.apiKey == "" {
		cfg.apiKey = envKey
	}
	if cfg.apiKey == "" && !cfg.insecure && !isLoopback(cfg.addr) {
		return fail(fmt.Errorf("refusing to serve %s without an API key: anyone who can reach it could use your provider credentials; "+
			"set RELAY_API_KEY, listen on 127.0.0.1, or pass -allow-unauthenticated", cfg.addr))
	}
	return cfg, nil
}

// isLoopback reports whether addr accepts connections from this machine only.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func serve(ctx context.Context, args []string, envKey string, stderr io.Writer) int {
	cfg, err := parseServe(args, envKey, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	logger := log.New(stderr, "relay: ", log.LstdFlags)
	eng, err := cfg.open()
	if err != nil {
		logger.Printf("engine: %v", err)
		return 1
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.addr)
	if err != nil {
		logger.Printf("listen: %v", err)
		return 1
	}
	server := &http.Server{
		Handler:           httpapi.NewWithOptions(eng, httpapi.Options{APIKey: cfg.apiKey}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	auth := "API key required"
	if cfg.apiKey == "" {
		auth = "no authentication"
	}
	logger.Printf("listening on %s (%s)", listener.Addr(), auth)
	if health := eng.CatalogHealth(ctx); health.Models == 0 {
		logger.Printf("%s, so requests will fail; run: relay refresh, then relay doctor", cmp.Or(health.Error, "no model list yet"))
	}

	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case err := <-failed:
		logger.Printf("serve: %v", err)
		return 1
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		logger.Printf("shutdown: %v", err)
		_ = server.Close()
	}
	return 0
}
