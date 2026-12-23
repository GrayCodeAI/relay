package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/engine"
)

// commonFlags are the flags of every command that opens the engine.
type commonFlags struct {
	stateDir    string
	catalogPath string
	envKeys     bool
	json        bool
}

func (c *commonFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&c.stateDir, "state-dir", "", "state directory for catalog/provider config (default: Relay's host-neutral default)")
	flags.StringVar(&c.catalogPath, "catalog", "", "catalog cache path (default: derived from state-dir / Relay default)")
	flags.BoolVar(&c.envKeys, "env-keys", false, "also use provider keys from the environment, such as OPENAI_API_KEY (for machines without a keychain)")
}

func (c *commonFlags) open() (*engine.Engine, error) {
	opts := engine.Options{StateDir: c.stateDir, CatalogPath: c.catalogPath}
	if c.envKeys {
		opts.SecretStore = envStore{credentials.DefaultStore()}
	}
	return engine.New(opts)
}

// envStore reads a secret from the environment before the store it wraps.
type envStore struct{ credentials.Store }

func (s envStore) Get(ctx context.Context, account string) (string, error) {
	if value := strings.TrimSpace(os.Getenv(credentials.EnvForAccount(account))); value != "" {
		return value, nil
	}
	secret, err := s.Store.Get(ctx, account)
	if err != nil {
		// Without a keychain there is simply no secret besides the environment's.
		return "", credentials.ErrNotFound
	}
	return secret, nil
}

// command is a subcommand that runs once against the engine and exits.
type command struct {
	usage    string // its arguments
	min, max int    // how many it takes
	run      func(*session) error
}

// session is one run of a command.
type session struct {
	ctx            context.Context
	eng            *engine.Engine
	args           []string
	json           bool
	envKeys        bool
	provider       string
	stdin          io.Reader
	stdout, stderr io.Writer
}

// errReported ends a command with status 1 after it printed why.
var errReported = errors.New("reported")

var commands = map[string]command{
	"login":     {usage: "PROVIDER", min: 1, max: 1, run: login},
	"logout":    {usage: "PROVIDER", min: 1, max: 1, run: logout},
	"use":       {usage: "PROVIDER MODEL", min: 2, max: 2, run: use},
	"refresh":   {usage: "[PROVIDER]", max: 1, run: refresh},
	"providers": {run: providers},
	"models":    {usage: "[PROVIDER]", max: 1, run: models},
	"route":     {usage: "[MODEL]", max: 1, run: route},
	"doctor":    {run: doctor},
}

func (c command) execute(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var common commonFlags
	s := &session{ctx: ctx, stdin: stdin, stdout: stdout, stderr: stderr}
	flags := flag.NewFlagSet("relay "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	common.register(flags)
	flags.BoolVar(&common.json, "json", false, "print JSON")
	if name == "route" {
		flags.StringVar(&s.provider, "provider", "", "provider the request asks for")
	}
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: relay %s [flags] %s\n", name, c.usage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() < c.min || flags.NArg() > c.max {
		flags.Usage()
		return 2
	}
	eng, err := common.open()
	if err == nil {
		s.eng, s.args, s.json, s.envKeys = eng, flags.Args(), common.json, common.envKeys
		err = c.run(s)
	}
	switch {
	case err == nil:
		return 0
	case engine.IsCatalogCacheRequired(err) && errors.Is(err, fs.ErrNotExist):
		_, _ = fmt.Fprintln(stderr, "relay: there is no model list yet; run: relay refresh")
	case !errors.Is(err, errReported):
		_, _ = fmt.Fprintf(stderr, "relay: %v\n", err)
	}
	return 1
}

func (s *session) arg(i int) string {
	if i < len(s.args) {
		return s.args[i]
	}
	return ""
}

func (s *session) printf(format string, args ...any) { _, _ = fmt.Fprintf(s.stdout, format, args...) }

func (s *session) printJSON(v any) error {
	encoder := json.NewEncoder(s.stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(v)
}

// login reads the key from standard input, never from an argument, which
// other users of the machine could see.
func login(s *session) error {
	provider := s.arg(0)
	secret, err := s.readSecret("Key for " + provider + ": ")
	if err != nil {
		return err
	}
	if secret == "" {
		return errors.New("no key given; type it, or pipe it in: relay login " + provider + " < key.txt")
	}
	status, err := s.eng.SaveCredential(s.ctx, provider, secret)
	if err != nil {
		return err // says whether the key was saved
	}
	if _, err := s.eng.ApplyCredentials(s.ctx, provider); err != nil {
		return fmt.Errorf("the key is saved, but the model list could not be refreshed: %w", err)
	}
	if s.json {
		return s.printJSON(status)
	}
	s.printf("Saved the key for %s. Choose a model with: relay use %s MODEL\n", provider, provider)
	return nil
}

func (s *session) readSecret(prompt string) (string, error) {
	if file, ok := s.stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		_, _ = fmt.Fprint(s.stderr, prompt)
		secret, err := term.ReadPassword(int(file.Fd()))
		_, _ = fmt.Fprintln(s.stderr)
		return strings.TrimSpace(string(secret)), err
	}
	line, err := bufio.NewReader(s.stdin).ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return strings.TrimSpace(line), err
}

func logout(s *session) error {
	if err := s.eng.RemoveCredential(s.ctx, s.arg(0)); err != nil {
		return err
	}
	s.printf("Removed the key for %s.\n", s.arg(0))
	return nil
}

func use(s *session) error {
	if err := s.eng.SetSelection(s.ctx, s.arg(0), s.arg(1)); err != nil {
		return err
	}
	saved := s.eng.ActiveSelection(s.ctx)
	s.printf("Requests that name no model now go to %s on %s.\n", saved.Model, saved.Provider)
	return nil
}

func refresh(s *session) error {
	snapshot, err := s.eng.ApplyCredentials(s.ctx, s.arg(0))
	if err != nil {
		return err
	}
	s.printf("%d models listed in %s\n", len(snapshot.Models), snapshot.CachePath)
	return nil
}

func providers(s *session) error {
	gateways := s.eng.Gateways(s.ctx)
	if s.json {
		return s.printJSON(gateways)
	}
	return s.table("PROVIDER\tSTATUS\tMODELS\tKEY", func(row func(...any)) {
		for _, gateway := range gateways {
			status := "-"
			switch {
			case gateway.Active && gateway.DeploymentConfigured:
				status = "in use"
			case gateway.Active:
				status = "chosen, not configured"
			case gateway.DeploymentConfigured:
				status = "configured"
			}
			row(gateway.ID, status, gateway.ModelCount, gateway.CredentialEnv)
		}
	})
}

func models(s *session) error {
	list, err := s.eng.ListModels(s.ctx, s.arg(0), false)
	if err != nil {
		return err
	}
	if s.json {
		return s.printJSON(list)
	}
	return s.table("MODEL\tPROVIDER\tCONTEXT\tINPUT $/1M\tOUTPUT $/1M", func(row func(...any)) {
		for _, model := range list {
			input, output := &model.InputPricePer1M, &model.OutputPricePer1M
			if !model.PriceKnown {
				input, output = nil, nil
			}
			window := "unknown"
			if model.ContextWindow > 0 {
				window = fmt.Sprint(model.ContextWindow)
			}
			row(model.ID, model.GatewayID, window, price(input), price(output))
		}
	})
}

// price prints USD per million tokens; an unknown price is not a zero one.
func price(value *float64) string {
	switch {
	case value == nil:
		return "unknown"
	case *value == 0:
		return "free"
	default:
		return fmt.Sprintf("%.4g", *value)
	}
}

func route(s *session) error {
	decision, err := s.eng.ExplainRoute(s.ctx, engine.SelectionRequest{Preference: engine.Preference{
		PreferredProvider: s.provider, PreferredModelID: s.arg(0),
	}})
	if err != nil {
		return err
	}
	if s.json {
		return s.printJSON(decision)
	}
	s.printf("%s on %s: %s\n", decision.Model, decision.Provider, reasons[decision.Reason])
	if decision.Private {
		s.printf("Private: the request never goes to another provider.\n")
	}
	if len(decision.Candidates) > 0 {
		s.printf("\nTried in this order, each stage after the one before it failed:\n")
	}
	if err := s.table("STAGE\tPROVIDER\tDEPLOYMENT\tMODEL\tINPUT $/1M\tOUTPUT $/1M\tNOTE", func(row func(...any)) {
		for _, option := range decision.Candidates {
			note := ""
			if option.Paused {
				note = "paused after repeated failures"
			}
			row(option.Stage+1, option.Provider, option.DeploymentID, option.NativeModel, price(option.InputPricePer1M), price(option.OutputPricePer1M), note)
		}
	}); err != nil {
		return err
	}
	for i, excluded := range decision.Excluded {
		if i == 0 {
			s.printf("\nAlso serve the model, but not used:\n")
		}
		s.printf("  %s: %s\n", excluded.DeploymentID, exclusions[excluded.Reason])
	}
	return nil
}

var reasons = map[engine.RouteReason]string{
	engine.ReasonRequested:      "asked for",
	engine.ReasonSaved:          "the saved choice",
	engine.ReasonModelElsewhere: "the saved provider doesn't serve this model",
	engine.ReasonCapabilities:   "chosen for what the request needs",
}

var exclusions = map[string]string{
	"not_configured":  "no key or address configured",
	"private_request": "the request is private to its provider",
}

func doctor(s *session) error {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	report := s.eng.Preflight(ctx)
	var unused []string
	if !s.envKeys {
		for _, gateway := range s.eng.Gateways(ctx) {
			if gateway.CredentialEnv != "" && !gateway.CredentialConfigured && os.Getenv(gateway.CredentialEnv) != "" {
				unused = append(unused, gateway.CredentialEnv)
			}
		}
	}
	if s.json {
		if err := s.printJSON(struct {
			engine.PreflightReport
			UnusedEnvKeys []string `json:"unused_env_keys,omitempty"`
		}{report, unused}); err != nil {
			return err
		}
	} else {
		for _, check := range report.Checks {
			s.printf("%-5s %s: %s\n", check.Status, check.Name, check.Detail)
			if fix := fixes[check.Name]; fix != "" && check.Status == engine.CheckFail {
				s.printf("      fix: %s\n", fix)
			}
		}
		if len(unused) > 0 {
			s.printf("note  set in the environment but not used: %s; pass -env-keys to use them\n", strings.Join(unused, ", "))
		}
		if report.Ready {
			s.printf("\nReady. The provider itself was not contacted.\n")
		}
	}
	if !report.Ready {
		return errReported
	}
	return nil
}

var fixes = map[string]string{
	"catalog":     "relay refresh",
	"credentials": "relay login PROVIDER, or pass -env-keys",
	"model":       "relay use PROVIDER MODEL (relay models PROVIDER lists them)",
}

func (s *session) table(header string, rows func(row func(...any))) error {
	writer := tabwriter.NewWriter(s.stdout, 0, 4, 2, ' ', 0)
	printed := false
	rows(func(cells ...any) {
		if !printed {
			_, _ = fmt.Fprintln(writer, header)
			printed = true
		}
		text := make([]string, len(cells))
		for i, cell := range cells {
			text[i] = fmt.Sprint(cell)
		}
		_, _ = fmt.Fprintln(writer, strings.Join(text, "\t"))
	})
	return writer.Flush()
}
