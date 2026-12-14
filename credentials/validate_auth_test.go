package credentials

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestValidateHelpers(t *testing.T) {
	t.Parallel()
	val, rej, ok := NormalizeAPIKey("  sk-valid-123!  ")
	if !ok || val != "sk-valid-123!" || rej != APIKeyRejectionNone {
		t.Fatalf("unexpected valid key normalize: val=%q rej=%q ok=%v", val, rej, ok)
	}
	if _, rej, ok := NormalizeAPIKey("   "); ok || rej != APIKeyRejectionEmpty {
		t.Fatalf("expected empty rejection, got rej=%q ok=%v", rej, ok)
	}
	if _, rej, ok := NormalizeAPIKey("sk bad space"); ok || rej != APIKeyRejectionIllegalCharacters {
		t.Fatalf("expected illegalCharacters rejection on space, got rej=%q ok=%v", rej, ok)
	}
	if !IsCredentialRefName("DEEPSEEK_API_KEY") || IsCredentialRefName("123BAD") {
		t.Fatal("credential ref validation mismatch")
	}
	key, err := FormatCredentialKey("llm-pi-ai", "openai-codex")
	if err != nil {
		t.Fatal(err)
	}
	s, id, err := ParseCredentialKey(key)
	if err != nil || s != "llm-pi-ai" || id != "openai-codex" {
		t.Fatalf("ParseCredentialKey mismatch: s=%q id=%q err=%v", s, id, err)
	}
}

type fakeInteraction struct {
	notices []AuthorizationNotice
	reply   string
	err     error
}

func (f *fakeInteraction) Notify(n AuthorizationNotice) { f.notices = append(f.notices, n) }
func (f *fakeInteraction) Prompt(context.Context, AuthorizationPrompt) (string, error) {
	return f.reply, f.err
}

func TestAuthorizationRegistry_LifecycleAndMutualExclusion(t *testing.T) {
	t.Parallel()
	store := &MapStore{}
	var settled []AuthorizationSettlement
	reg := NewAuthorizationRegistry(store, func(_ string, s AuthorizationSettlement) {
		settled = append(settled, s)
	})

	started := make(chan struct{})
	release := make(chan struct{})
	if err := reg.RegisterFlow(AuthorizationFlow{
		Key:     "deepseek/oauth",
		Label:   "DeepSeek OAuth",
		Methods: []AuthorizationMethod{{ID: "oauth", Label: "Browser"}},
		Run: func(ctx context.Context, sess *AuthorizationSession) error {
			close(started)
			<-release
			tok, err := sess.Interaction.Prompt(ctx, AuthorizationPrompt{Message: "Paste code"})
			if err != nil {
				return err
			}
			return sess.Commit(ctx, "deepseek_oauth", tok)
		},
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		st, err := reg.Begin(t.Context(), "deepseek/oauth", "", &fakeInteraction{reply: "tok-99"})
		if err != nil || st != SettlementAuthorized {
			t.Errorf("first Begin failed: st=%q err=%v", st, err)
		}
	}()

	<-started
	if _, err := reg.Begin(t.Context(), "deepseek/oauth", "", &fakeInteraction{}); err == nil || !strings.Contains(err.Error(), "already in flight") {
		t.Fatalf("expected ALREADY_IN_FLIGHT rejection, got %v", err)
	}
	close(release)
	wg.Wait()

	gotSecret, err := store.Get(t.Context(), "deepseek_oauth")
	if err != nil || gotSecret != "tok-99" {
		t.Fatalf("stored secret = %q err=%v", gotSecret, err)
	}
	if len(settled) != 1 || settled[0] != SettlementAuthorized {
		t.Fatalf("unexpected settled events: %v", settled)
	}
}
