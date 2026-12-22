// Command bench measures what Relay adds to a request and how it behaves when
// providers fail. The providers are simulated in this process: nothing leaves
// the machine, no key is needed, and the numbers say nothing about real
// models.
//
//	go run ./internal/bench            # a table
//	go run ./internal/bench -json      # the same as JSON
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/engine"
	"github.com/GrayCodeAI/relay/httpapi"
)

const (
	model      = "openai/gpt-4o"
	key        = "synthetic-secret-1234567890"
	firstToken = 50 * time.Millisecond
	chunkEvery = 5 * time.Millisecond
	chunks     = 20
)

// simulated is one provider. fault says how it fails; "" is healthy.
type simulated struct {
	deployment, env string
	server          *httptest.Server
	calls           atomic.Int64
	fault           atomic.Value
}

func newSimulated(deployment, env string) *simulated {
	s := &simulated{deployment: deployment, env: env}
	s.fault.Store("")
	s.server = httptest.NewServer(s)
	return s
}

func (s *simulated) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.calls.Add(1)
	_, _ = io.Copy(io.Discard, r.Body)
	fault, _ := s.fault.Load().(string)
	var status int
	if _, err := fmt.Sscanf(fault, "status %d", &status); err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"simulated %d"}}`, status)
		return
	}
	if fault == "drops the connection" {
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	controller := http.NewResponseController(w)
	pause := time.NewTimer(firstToken)
	defer pause.Stop()
	for i := range chunks {
		select {
		case <-pause.C:
		case <-r.Context().Done():
			return
		}
		if fault == "breaks off mid-answer" && i == chunks/2 {
			panic(http.ErrAbortHandler)
		}
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word%d \"}}]}\n\n", i)
		_ = controller.Flush()
		pause.Reset(chunkEvery)
	}
	_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

// world is an engine whose only providers are simulated.
type world struct {
	providers []*simulated
	engine    *engine.Engine
	dir       string
}

func newWorld(providers ...*simulated) (*world, error) {
	dir, err := os.MkdirTemp("", "relay-bench-")
	if err != nil {
		return nil, err
	}
	w := &world{providers: providers, dir: dir}
	seed := catalog.SeedCatalog()
	seed.Offerings = slices.DeleteFunc(seed.Offerings, func(o catalog.ModelOffering) bool { return o.CanonicalModelID == model })
	cfg := config.ProviderConfig{ActiveProvider: "openai", ActiveModel: model, Deployments: map[string]config.DeploymentConfig{}}
	store := &credentials.MapStore{}
	for _, p := range providers {
		seed.Offerings = append(seed.Offerings, catalog.ModelOffering{
			ID: p.deployment + ":" + model, CanonicalModelID: model, DeploymentID: p.deployment,
			NativeModelID: model, Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
		})
		cfg.Deployments[p.deployment] = config.DeploymentConfig{BaseURL: p.server.URL + "/v1"}
		if err := store.Set(context.Background(), credentials.AccountForEnv(p.env), key); err != nil {
			return w, err
		}
	}
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &seed); err != nil {
		return w, err
	}
	if err := config.SaveProviderConfig(&cfg, filepath.Join(dir, "provider.json")); err != nil {
		return w, err
	}
	w.engine, err = engine.New(engine.Options{StateDir: dir, SecretStore: store})
	return w, err
}

func (w *world) close() {
	for _, p := range w.providers {
		p.server.Close()
	}
	_ = os.RemoveAll(w.dir)
}

// answer is what a client saw of one request.
type answer struct {
	first, total time.Duration
	words        int
	provider     string
	err          error
}

type client func(context.Context) answer

// overHTTP reads a chat completion stream as any OpenAI client would.
func overHTTP(base string, httpClient *http.Client) client {
	body := []byte(`{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	return func(ctx context.Context) (a answer) {
		start := time.Now()
		defer func() { a.total = time.Since(start) }()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return answer{err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			return answer{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return answer{err: fmt.Errorf("status %d", resp.StatusCode)}
		}
		done := false
		for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
			line := lines.Text()
			if strings.Contains(line, `"content":"word`) {
				if a.words == 0 {
					a.first = time.Since(start)
				}
				a.words++
			}
			done = done || line == "data: [DONE]"
		}
		if !done {
			a.err = errors.New("the stream ended early")
		}
		return a
	}
}

func embedded(eng *engine.Engine) client {
	return func(ctx context.Context) (a answer) {
		start := time.Now()
		defer func() { a.total = time.Since(start) }()
		stream, err := eng.Stream(ctx, engine.GenerateRequest{Messages: []engine.Message{{Role: "user", Content: "hi"}}})
		if err != nil {
			return answer{err: err}
		}
		defer func() { _ = stream.Close() }()
		for stream.Next() {
			event := stream.Event()
			if event.Route != nil {
				a.provider = event.Route.Provider
			}
			if strings.HasPrefix(event.Content, "word") {
				if a.words == 0 {
					a.first = time.Since(start)
				}
				a.words++
			}
		}
		a.err = stream.Err()
		return a
	}
}

// Load is one path at one concurrency.
type Load struct {
	Path        string  `json:"path"`
	Concurrency int     `json:"concurrency"`
	Requests    int     `json:"requests"`
	Errors      int     `json:"errors"`
	PerSecond   float64 `json:"requests_per_second"`
	FirstP50    float64 `json:"first_token_p50_ms"`
	FirstP99    float64 `json:"first_token_p99_ms"`
	TotalP50    float64 `json:"total_p50_ms"`
	TotalP99    float64 `json:"total_p99_ms"`
}

func load(ctx context.Context, path string, ask client, concurrency, requests int) Load {
	answers := make([]answer, requests)
	var next atomic.Int64
	var workers sync.WaitGroup
	start := time.Now()
	for range concurrency {
		workers.Go(func() {
			for i := next.Add(1) - 1; i < int64(requests); i = next.Add(1) - 1 {
				answers[i] = ask(ctx)
			}
		})
	}
	workers.Wait()
	elapsed := time.Since(start)
	result := Load{Path: path, Concurrency: concurrency, Requests: requests, PerSecond: float64(requests) / elapsed.Seconds()}
	var first, total []time.Duration
	for _, a := range answers {
		if a.err != nil || a.words != chunks {
			result.Errors++
			continue
		}
		first, total = append(first, a.first), append(total, a.total)
	}
	result.FirstP50, result.FirstP99 = percentile(first, 50), percentile(first, 99)
	result.TotalP50, result.TotalP99 = percentile(total, 50), percentile(total, 99)
	return result
}

func percentile(durations []time.Duration, p int) float64 {
	if len(durations) == 0 {
		return 0
	}
	slices.Sort(durations)
	return float64(durations[(len(durations)-1)*p/100].Microseconds()) / 1000
}

// Failover is what a client saw when the chosen provider, OpenAI, failed and
// two others served the same model.
type Failover struct {
	Fault    string           `json:"fault"`
	Request  int              `json:"request"`
	Outcome  string           `json:"outcome"`
	Provider string           `json:"provider,omitempty"`
	Words    int              `json:"words"`
	Millis   float64          `json:"total_ms"`
	Calls    map[string]int64 `json:"calls"`
}

func failovers(ctx context.Context, fault string, requests int) ([]Failover, error) {
	w, err := newWorld(newSimulated("openai-direct", "OPENAI_API_KEY"), newSimulated("openrouter", "OPENROUTER_API_KEY"), newSimulated("deepseek-direct", "DEEPSEEK_API_KEY"))
	if w != nil {
		defer w.close()
	}
	if err != nil {
		return nil, err
	}
	w.providers[0].fault.Store(fault)
	ask := embedded(w.engine)
	var results []Failover
	for i := range requests {
		before := map[string]int64{}
		for _, p := range w.providers {
			before[p.deployment] = p.calls.Load()
		}
		a := ask(ctx)
		result := Failover{Fault: fault, Request: i + 1, Outcome: "complete", Provider: a.provider, Words: a.words, Millis: float64(a.total.Milliseconds()), Calls: map[string]int64{}}
		switch {
		case a.err != nil:
			result.Outcome = "error reported"
		case a.words != chunks:
			result.Outcome = "WRONG: incomplete but reported as complete"
		}
		for _, p := range w.providers {
			result.Calls[p.deployment] = p.calls.Load() - before[p.deployment]
		}
		results = append(results, result)
	}
	return results, nil
}

type report struct {
	Commit      string     `json:"commit"`
	Go          string     `json:"go"`
	Platform    string     `json:"platform"`
	CPUs        int        `json:"cpus"`
	LoadAverage string     `json:"load_average,omitempty"`
	Provider    string     `json:"simulated_provider"`
	Load        []Load     `json:"load"`
	Failover    []Failover `json:"failover"`
}

func measure(ctx context.Context, perWorker, rounds int) (*report, error) {
	r := &report{
		Commit: "unknown", Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, CPUs: runtime.NumCPU(),
		Provider: fmt.Sprintf("first token after %s, then %d chunks %s apart", firstToken, chunks, chunkEvery),
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				r.Commit = setting.Value
			}
		}
	}
	if load, err := os.ReadFile("/proc/loadavg"); err == nil {
		r.LoadAverage = strings.TrimSpace(string(load))
	}

	w, err := newWorld(newSimulated("openai-direct", "OPENAI_API_KEY"))
	if w != nil {
		defer w.close()
	}
	if err != nil {
		return nil, err
	}
	gateway := httptest.NewServer(httpapi.NewWithOptions(w.engine, httpapi.Options{}))
	defer gateway.Close()
	transport := &http.Transport{MaxIdleConnsPerHost: 512}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport}
	paths := []struct {
		name string
		ask  client
	}{
		{"direct", overHTTP(w.providers[0].server.URL, httpClient)},
		{"embedded", embedded(w.engine)},
		{"gateway", overHTTP(gateway.URL, httpClient)},
	}
	for _, path := range paths { // open connections, fill caches
		if a := path.ask(ctx); a.err != nil {
			return nil, fmt.Errorf("%s: %w", path.name, a.err)
		}
	}
	for _, concurrency := range []int{1, 10, 50, 100, 250} {
		// Rounds take turns, so a busy moment on the machine hits every path.
		results := map[string][]Load{}
		for range rounds {
			for _, path := range paths {
				results[path.name] = append(results[path.name], load(ctx, path.name, path.ask, concurrency, max(concurrency*perWorker, 20)))
			}
		}
		for _, path := range paths {
			r.Load = append(r.Load, median(results[path.name]))
		}
	}

	for _, fault := range []string{"", "status 429", "status 500", "status 503", "status 402", "status 401", "drops the connection", "breaks off mid-answer"} {
		results, err := failovers(ctx, fault, 3)
		if err != nil {
			return nil, err
		}
		r.Failover = append(r.Failover, results...)
	}
	return r, nil
}

// median takes each figure's median over the rounds and adds up the counts.
func median(rounds []Load) Load {
	result := Load{Path: rounds[0].Path, Concurrency: rounds[0].Concurrency}
	for _, round := range rounds {
		result.Requests += round.Requests
		result.Errors += round.Errors
	}
	middle := func(figure func(Load) float64) float64 {
		values := make([]float64, len(rounds))
		for i, round := range rounds {
			values[i] = figure(round)
		}
		slices.Sort(values)
		return values[len(values)/2]
	}
	result.PerSecond = middle(func(l Load) float64 { return l.PerSecond })
	result.FirstP50 = middle(func(l Load) float64 { return l.FirstP50 })
	result.FirstP99 = middle(func(l Load) float64 { return l.FirstP99 })
	result.TotalP50 = middle(func(l Load) float64 { return l.TotalP50 })
	result.TotalP99 = middle(func(l Load) float64 { return l.TotalP99 })
	return result
}

func (r *report) print(out io.Writer) {
	_, _ = fmt.Fprintf(out, "%s, %s, %d CPUs, load average %s\nSimulated provider: %s\n\n", r.Go, r.Platform, r.CPUs, r.LoadAverage, r.Provider)
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "AT ONCE\tPATH\tREQUESTS\tERRORS\tREQ/S\tFIRST TOKEN P50\tP99\tTOTAL P50\tP99 (ms)")
	for _, l := range r.Load {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%d\t%d\t%.0f\t%.1f\t%.1f\t%.1f\t%.1f\n", l.Concurrency, l.Path, l.Requests, l.Errors, l.PerSecond, l.FirstP50, l.FirstP99, l.TotalP50, l.TotalP99)
	}
	_, _ = fmt.Fprintln(table, "\nOPENAI\tREQUEST\tOUTCOME\tSERVED BY\tWORDS\tMS\tCALLS (openai, openrouter, deepseek)")
	for _, f := range r.Failover {
		fault := f.Fault
		if fault == "" {
			fault = "healthy"
		}
		_, _ = fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%d\t%.0f\t%d, %d, %d\n", fault, f.Request, f.Outcome, f.Provider, f.Words, f.Millis, f.Calls["openai-direct"], f.Calls["openrouter"], f.Calls["deepseek-direct"])
	}
	_ = table.Flush()
}

func main() {
	asJSON := flag.Bool("json", false, "print JSON")
	perWorker := flag.Int("per-worker", 4, "requests per simultaneous client and round")
	rounds := flag.Int("rounds", 5, "rounds per path and concurrency; the median counts")
	flag.Parse()
	slog.SetLogLoggerLevel(slog.LevelError) // the simulated failures are expected
	r, err := measure(context.Background(), *perWorker, *rounds)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
	if !*asJSON {
		r.print(os.Stdout)
		return
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(r)
}
