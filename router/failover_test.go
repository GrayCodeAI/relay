package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
)

// scripted answers with the next of its errors, and then without one.
type scripted struct {
	deploymentMockProvider
	errs    []error
	calls   int
	retries []bool // whether each call let the HTTP client retry
	onCall  func()
}

func (s *scripted) next(ctx context.Context) error {
	s.calls++
	if s.onCall != nil {
		s.onCall()
	}
	s.retries = append(s.retries, clientRetries(ctx))
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.calls <= len(s.errs) {
		return s.errs[s.calls-1]
	}
	return nil
}

func (s *scripted) Chat(ctx context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.RelayResponse, error) {
	if err := s.next(ctx); err != nil {
		return nil, err
	}
	return &core.RelayResponse{Content: "ok"}, nil
}

func (s *scripted) StreamChat(ctx context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	if err := s.next(ctx); err != nil {
		return nil, err
	}
	events := make(chan core.RelayStreamEvent, 2)
	events <- core.RelayStreamEvent{Type: "content", Content: "ok"}
	events <- core.RelayStreamEvent{Type: "done"}
	close(events)
	return &core.StreamResult{Events: events}, nil
}

type countingTransport struct{ calls int }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, errors.New("unreachable")
}

// clientRetries asks the HTTP client itself whether it would retry.
func clientRetries(ctx context.Context) bool {
	transport := &countingTransport{}
	req, _ := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, "http://127.0.0.1", nil)
	_, _ = core.DoWithRetry(req.Context(), &http.Client{Transport: transport}, req, core.NewRetryConfig(1, time.Nanosecond, time.Nanosecond), slog.New(slog.DiscardHandler))
	return transport.calls > 1
}

func status(code int) error {
	return &core.RelayError{StatusCode: code, Message: fmt.Sprintf("simulated %d", code)}
}

const failoverModel = "anthropic/claude-sonnet-4-6"

// newFailover routes to anthropic-direct, tried twice, and then to
// anthropic-vertex when there is one.
func newFailover(t *testing.T, breakers *CircuitBreakers, direct, vertex *scripted) *DeploymentRouter {
	t.Helper()
	deployments := map[string]DeploymentAdapter{"anthropic-direct": {Provider: direct}}
	stages := []RoutingStage{{Deployments: []DeploymentChoice{{DeploymentID: "anthropic-direct", Weight: 100}}, Retries: 1}}
	if vertex != nil {
		deployments["anthropic-vertex"] = DeploymentAdapter{Provider: vertex}
		stages = append(stages, RoutingStage{Deployments: []DeploymentChoice{{DeploymentID: "anthropic-vertex", Weight: 100}}})
	}
	r, err := NewDeploymentRouter(DeploymentRouterOptions{
		Catalog: testCompiledCatalog(t), Deployments: deployments, Breakers: breakers,
		Routing: RoutingPolicy{Providers: map[string][]RoutingStage{"anthropic": stages}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// bothWays runs test with whole answers and with streams.
func bothWays(t *testing.T, test func(t *testing.T, ask func(context.Context, *DeploymentRouter) error)) {
	messages := []core.RelayMessage{{Role: "user", Content: "hi"}}
	opts := core.ChatOptions{Model: failoverModel}
	t.Run("chat", func(t *testing.T) {
		test(t, func(ctx context.Context, r *DeploymentRouter) error {
			_, err := r.Chat(ctx, messages, opts)
			return err
		})
	})
	t.Run("stream", func(t *testing.T) {
		test(t, func(ctx context.Context, r *DeploymentRouter) error {
			stream, err := r.StreamChat(ctx, messages, opts)
			if err != nil {
				return err
			}
			for event := range stream.Events {
				if event.Error != "" {
					err = errors.New(event.Error)
				}
			}
			return err
		})
	})
}

// With another provider ready, a failing one is tried as often as its stage
// says; it used to be called four times as often, over several seconds.
func TestFailoverDoesNotWaitForTheClientsRetries(t *testing.T) {
	bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
		direct, vertex := &scripted{errs: []error{status(503), status(503), status(503)}}, &scripted{}
		if err := ask(t.Context(), newFailover(t, nil, direct, vertex)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(direct.retries, []bool{false, false}) || !slices.Equal(vertex.retries, []bool{true}) {
			t.Fatalf("client retries: direct %v, vertex %v; want two calls without, then one with", direct.retries, vertex.retries)
		}
	})
}

// A second key that is expired or out of credit must not turn a brief outage of
// the chosen provider into a failure: that one is asked again, patiently.
func TestABusyDeploymentIsAskedAgainWhenTheOthersRefuse(t *testing.T) {
	for _, refusal := range []int{401, 402, 404} {
		t.Run(fmt.Sprint(refusal), func(t *testing.T) {
			bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
				direct, vertex := &scripted{errs: []error{status(429), status(503)}}, &scripted{errs: []error{status(refusal)}}
				if err := ask(t.Context(), newFailover(t, nil, direct, vertex)); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(direct.retries, []bool{false, false, true}) || vertex.calls != 1 {
					t.Fatalf("client retries: %v, and %d calls to the other; want a last call with, after one to the other", direct.retries, vertex.calls)
				}
			})
		})
	}
}

func TestTheOnlyDeploymentKeepsTheClientsRetries(t *testing.T) {
	bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
		direct := &scripted{}
		if err := ask(t.Context(), newFailover(t, nil, direct, nil)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(direct.retries, []bool{true}) {
			t.Fatalf("client retries: %v, want one call with", direct.retries)
		}
	})
}

// A provider that is down was called eight times, and its user waited for all of
// them: the client's retries ran again for the stage's second attempt.
func TestTheClientsRetriesRunOncePerRequest(t *testing.T) {
	bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
		direct := &scripted{errs: []error{status(503), status(503), status(503)}}
		if err := ask(t.Context(), newFailover(t, nil, direct, nil)); err == nil {
			t.Fatal("no error from a provider that always fails")
		}
		if !slices.Equal(direct.retries, []bool{true, false}) {
			t.Fatalf("client retries: %v, want a last call without after one with", direct.retries)
		}
	})
}

// The last attempt can't hand over to the deployments its stage has left, so
// the client's retries are all that keeps a brief outage from ending the request.
func TestTheLastAttemptKeepsTheClientsRetries(t *testing.T) {
	bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
		every := &scripted{errs: []error{status(503)}}
		deployments := map[string]DeploymentAdapter{}
		stage := RoutingStage{Retries: 1}
		for _, id := range []string{"anthropic-direct", "anthropic-vertex", "anthropic-bedrock"} {
			deployments[id] = DeploymentAdapter{Provider: every}
			stage.Deployments = append(stage.Deployments, DeploymentChoice{DeploymentID: id, Weight: 100})
		}
		r, err := NewDeploymentRouter(DeploymentRouterOptions{
			Catalog: testCompiledCatalog(t), Deployments: deployments,
			Routing: RoutingPolicy{Providers: map[string][]RoutingStage{"anthropic": {stage}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := ask(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(every.retries, []bool{false, true}) {
			t.Fatalf("client retries: %v; want the first call without, the last one with", every.retries)
		}
	})
}

// One request tests a paused deployment. If it ends without an answer about
// the deployment's health, the next request must be able to test it again.
func TestAPausedDeploymentIsTestedAgainAfterAnInconclusiveTest(t *testing.T) {
	for name, inconclusive := range map[string]error{"rate limited": status(429), "key refused": status(401), "cancelled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			bothWays(t, func(t *testing.T, ask func(context.Context, *DeploymentRouter) error) {
				breakers := NewCircuitBreakers(CircuitBreakerConfig{Threshold: 1, Cooldown: time.Nanosecond})
				breakers.get("anthropic-direct").Failure()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				direct := &scripted{errs: []error{inconclusive, inconclusive}}
				if inconclusive == context.Canceled {
					direct.onCall = cancel
				}
				if err := ask(ctx, newFailover(t, breakers, direct, nil)); err == nil {
					t.Log("the inconclusive request reported no error")
				}
				// A cancelled stream ends for its reader before the router is done.
				for deadline := time.Now().Add(5 * time.Second); !breakers.get("anthropic-direct").Ready(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the deployment can never be tested again")
					}
				}
				if err := ask(t.Context(), newFailover(t, breakers, &scripted{}, nil)); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// A stream can take minutes, but its first output already shows that a paused
// deployment works again. Other requests must not be refused until it ends.
func TestALongStreamDoesNotKeepARecoveredDeploymentPaused(t *testing.T) {
	breakers := NewCircuitBreakers(CircuitBreakerConfig{Threshold: 1, Cooldown: time.Nanosecond})
	breakers.get("anthropic-direct").Failure()
	direct := &scriptedStreamProvider{name: "direct", events: []core.RelayStreamEvent{{Type: "content", Content: "one"}}, hold: true}
	r, err := NewDeploymentRouter(DeploymentRouterOptions{
		Catalog: testCompiledCatalog(t), Breakers: breakers,
		Deployments: map[string]DeploymentAdapter{"anthropic-direct": {Provider: direct}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := startRouterStream(t, t.Context(), r)
	for event := range stream.Events {
		if event.Content != "" {
			break
		}
	}
	if _, err := r.Chat(t.Context(), []core.RelayMessage{{Role: "user", Content: "hi"}}, core.ChatOptions{Model: failoverModel}); err != nil {
		t.Fatalf("while another request is being answered: %v", err)
	}
}
