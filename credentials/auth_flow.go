package credentials

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrAuthorizationDeclined indicates the human explicitly declined an interactive
// authorization prompt rather than the surface failing.
var ErrAuthorizationDeclined = errors.New("authorization prompt declined")

// AuthorizationSettlement describes the terminal outcome of one authorization attempt.
type AuthorizationSettlement string

const (
	SettlementAuthorized AuthorizationSettlement = "authorized"
	SettlementCancelled  AuthorizationSettlement = "cancelled"
	SettlementFailed     AuthorizationSettlement = "failed"
)

// AuthorizationMethod declares one sign-in mechanism supported by an authorization flow.
type AuthorizationMethod struct {
	ID    string
	Label string
}

// AuthorizationNotice communicates non-blocking human progress (browser URL, device code).
type AuthorizationNotice struct {
	Message string
	URL     string
	Code    string
}

// AuthorizationPrompt requests interactive user input during an authorization flow.
type AuthorizationPrompt struct {
	Message string
	Secret  bool
}

// AuthorizationInteraction bridges an authorization flow to the host surface.
type AuthorizationInteraction interface {
	Notify(notice AuthorizationNotice)
	Prompt(ctx context.Context, prompt AuthorizationPrompt) (string, error)
}

// AuthorizationSession exposes attempt-scoped controls to a registered flow runner.
type AuthorizationSession struct {
	Method      string
	Interaction AuthorizationInteraction
	commitFn    func(ctx context.Context, account, secret string) error
}

// Commit persists a credential inside the active store unless cancelled.
func (s *AuthorizationSession) Commit(ctx context.Context, account, secret string) error {
	return s.commitFn(ctx, account, secret)
}

// AuthorizationFlow defines how a provider obtains interactive credentials (OAuth/device code).
type AuthorizationFlow struct {
	Key     string
	Label   string
	Methods []AuthorizationMethod
	Run     func(ctx context.Context, session *AuthorizationSession) error
}

// AuthorizationEntry summarizes a registered flow's public metadata and live state.
type AuthorizationEntry struct {
	Key      string
	Label    string
	Methods  []AuthorizationMethod
	InFlight bool
}

type inFlightAuth struct {
	cancel     context.CancelFunc
	committing bool
	committed  bool
}

// AuthorizationRegistry coordinates interactive credential flows with one active
// attempt per credential key at a time and race-safe cancellation vs commit.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-credentials/authorization.
type AuthorizationRegistry struct {
	mu       sync.Mutex
	store    Store
	flows    map[string]AuthorizationFlow
	running  map[string]*inFlightAuth
	onSettle func(key string, settlement AuthorizationSettlement)
}

// NewAuthorizationRegistry creates a registry backed by store (defaults to DefaultStore).
func NewAuthorizationRegistry(store Store, onSettle func(key string, settlement AuthorizationSettlement)) *AuthorizationRegistry {
	if store == nil {
		store = DefaultStore()
	}
	return &AuthorizationRegistry{
		store:    store,
		flows:    make(map[string]AuthorizationFlow),
		running:  make(map[string]*inFlightAuth),
		onSettle: onSettle,
	}
}

// RegisterFlow registers a flow for flow.Key, returning ErrAlreadyRegistered semantics on duplicates.
func (r *AuthorizationRegistry) RegisterFlow(flow AuthorizationFlow) error {
	if flow.Key == "" || flow.Run == nil || len(flow.Methods) == 0 {
		return errors.New("authorization: key, methods, and runner are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.flows[flow.Key]; exists {
		return fmt.Errorf("authorization: duplicate flow for %q", flow.Key)
	}
	r.flows[flow.Key] = flow
	return nil
}

// List returns every registered flow in unspecified order with its live InFlight flag.
func (r *AuthorizationRegistry) List() []AuthorizationEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]AuthorizationEntry, 0, len(r.flows))
	for _, f := range r.flows {
		_, active := r.running[f.Key]
		out = append(out, AuthorizationEntry{
			Key:      f.Key,
			Label:    f.Label,
			Methods:  append([]AuthorizationMethod(nil), f.Methods...),
			InFlight: active,
		})
	}
	return out
}

// Cancel withdraws an in-flight authorization attempt for key unless it has entered Commit.
func (r *AuthorizationRegistry) Cancel(key string) {
	r.mu.Lock()
	inf, ok := r.running[key]
	if ok && !inf.committing {
		inf.cancel()
	}
	r.mu.Unlock()
}

// Begin executes one interactive authorization attempt for key and method.
// Concurrent attempts for the same key are rejected immediately.
func (r *AuthorizationRegistry) Begin(ctx context.Context, key, method string, interaction AuthorizationInteraction) (AuthorizationSettlement, error) {
	r.mu.Lock()
	flow, exists := r.flows[key]
	if !exists {
		r.mu.Unlock()
		return SettlementFailed, fmt.Errorf("authorization: no flow registered for %q", key)
	}
	if method == "" {
		method = flow.Methods[0].ID
	}
	methodValid := false
	for _, m := range flow.Methods {
		if m.ID == method {
			methodValid = true
			break
		}
	}
	if !methodValid {
		r.mu.Unlock()
		return SettlementFailed, fmt.Errorf("authorization: unknown method %q for %q", method, key)
	}
	if _, busy := r.running[key]; busy {
		r.mu.Unlock()
		return SettlementFailed, fmt.Errorf("authorization: attempt already in flight for %q", key)
	}
	if ctx.Err() != nil {
		r.mu.Unlock()
		return SettlementCancelled, nil
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	inf := &inFlightAuth{cancel: cancel}
	r.running[key] = inf
	store := r.store
	r.mu.Unlock()

	settlement := SettlementFailed
	defer func() {
		cancel()
		r.mu.Lock()
		delete(r.running, key)
		cb := r.onSettle
		r.mu.Unlock()
		if cb != nil {
			cb(key, settlement)
		}
	}()

	session := &AuthorizationSession{
		Method:      method,
		Interaction: interaction,
		commitFn: func(commitCtx context.Context, account, secret string) error {
			r.mu.Lock()
			if attemptCtx.Err() != nil {
				r.mu.Unlock()
				return attemptCtx.Err()
			}
			inf.committing = true
			r.mu.Unlock()
			defer func() {
				r.mu.Lock()
				inf.committing = false
				r.mu.Unlock()
			}()

			if err := store.Set(commitCtx, account, secret); err != nil {
				return err
			}
			r.mu.Lock()
			inf.committed = true
			r.mu.Unlock()
			return nil
		},
	}

	runErr := flow.Run(attemptCtx, session)
	if runErr != nil {
		if errors.Is(runErr, ErrAuthorizationDeclined) || errors.Is(runErr, context.Canceled) {
			settlement = SettlementCancelled
			return SettlementCancelled, nil
		}
		return SettlementFailed, runErr
	}
	r.mu.Lock()
	committed := inf.committed
	r.mu.Unlock()
	if !committed {
		return SettlementFailed, fmt.Errorf("authorization: flow for %q completed without committing a credential", key)
	}
	settlement = SettlementAuthorized
	return SettlementAuthorized, nil
}
