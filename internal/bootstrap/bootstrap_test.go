package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"localirs/internal/app"
	"localirs/internal/paimon"
)

const testWebhookURL = "http://localirs.lan:8090/webhooks/paimon"

// fakeClient is a fake Paimon client recording every call it receives.
// Ensure's own tests use this instead of an httptest.Server: the wire shape
// is Task 6's concern and already tested there, so this package only needs
// to prove the matching and creation logic against the client interface.
type fakeClient struct {
	sources       []paimon.Source
	subscriptions []paimon.Subscription

	createSourceCalls       []paimon.CreateSourceInput
	listSourcesCalls        []map[string]string
	createSubscriptionCalls []paimon.CreateSubscriptionInput
	listSubscriptionsCalls  int

	createSourceErr       error
	listSourcesErr        error
	createSubscriptionErr error
	listSubscriptionsErr  error
}

func (f *fakeClient) ListSources(_ context.Context, labels map[string]string) ([]paimon.Source, error) {
	f.listSourcesCalls = append(f.listSourcesCalls, labels)
	if f.listSourcesErr != nil {
		return nil, f.listSourcesErr
	}
	// Mirrors the real Paimon contract: ListSources filters by label
	// server-side (internal/paimon/client.go's own doc comment), so the fake
	// only returns sources carrying every requested label rather than every
	// source it holds. This is what lets the idempotency test prove Ensure's
	// match logic rather than a fake that always hands back everything.
	matched := make([]paimon.Source, 0, len(f.sources))
	for _, source := range f.sources {
		match := true
		for key, value := range labels {
			if source.Labels[key] != value {
				match = false
				break
			}
		}
		if match {
			matched = append(matched, source)
		}
	}
	return matched, nil
}

func (f *fakeClient) CreateSource(_ context.Context, input paimon.CreateSourceInput) (paimon.Source, error) {
	f.createSourceCalls = append(f.createSourceCalls, input)
	if f.createSourceErr != nil {
		return paimon.Source{}, f.createSourceErr
	}
	source := paimon.Source{
		ID:            uuid.New(),
		Name:          input.Name,
		ConnectorType: input.ConnectorType,
		Labels:        input.Labels,
	}
	f.sources = append(f.sources, source)
	return source, nil
}

func (f *fakeClient) ListSubscriptions(context.Context) ([]paimon.Subscription, error) {
	f.listSubscriptionsCalls++
	if f.listSubscriptionsErr != nil {
		return nil, f.listSubscriptionsErr
	}
	return f.subscriptions, nil
}

func (f *fakeClient) CreateSubscription(_ context.Context, input paimon.CreateSubscriptionInput) (paimon.Subscription, error) {
	f.createSubscriptionCalls = append(f.createSubscriptionCalls, input)
	if f.createSubscriptionErr != nil {
		return paimon.Subscription{}, f.createSubscriptionErr
	}
	var sourceID *uuid.UUID
	if input.SourceID != nil {
		parsed, err := uuid.Parse(*input.SourceID)
		if err != nil {
			return paimon.Subscription{}, err
		}
		sourceID = &parsed
	}
	subscription := paimon.Subscription{
		ID:       uuid.New(),
		URL:      input.URL,
		Events:   input.Events,
		SourceID: sourceID,
	}
	f.subscriptions = append(f.subscriptions, subscription)
	return subscription, nil
}

func TestEnsureCreatesTheSourceAndSubscriptionOnFirstStart(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if !result.SourceCreated {
		t.Error("result.SourceCreated = false, want true")
	}
	if !result.SubscriptionCreated {
		t.Error("result.SubscriptionCreated = false, want true")
	}
	if len(fake.createSourceCalls) != 1 {
		t.Errorf("CreateSource called %d times, want 1", len(fake.createSourceCalls))
	}
	if len(fake.createSubscriptionCalls) != 1 {
		t.Errorf("CreateSubscription called %d times, want 1", len(fake.createSubscriptionCalls))
	}
}

// TestEnsureCreatesNothingOnSecondStart is the whole point of this task. It
// reuses one fake across two calls so the second Ensure sees, through
// ListSources and ListSubscriptions, exactly the rows the first call
// created -- proving the match logic works rather than assuming it, the way
// a fake that always returned empty would.
func TestEnsureCreatesNothingOnSecondStart(t *testing.T) {
	fake := &fakeClient{}
	opts := Options{WebhookURL: testWebhookURL}

	first, err := Ensure(context.Background(), fake, opts)
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}

	second, err := Ensure(context.Background(), fake, opts)
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}

	if second.SourceCreated {
		t.Error("second Ensure created a source; want it to find the first one")
	}
	if second.SubscriptionCreated {
		t.Error("second Ensure created a subscription; want it to find the first one")
	}
	if second.SourceID != first.SourceID {
		t.Errorf("second Ensure matched source %s, want %s", second.SourceID, first.SourceID)
	}
	if second.SubscriptionID != first.SubscriptionID {
		t.Errorf("second Ensure matched subscription %s, want %s", second.SubscriptionID, first.SubscriptionID)
	}
	if got := len(fake.createSourceCalls); got != 1 {
		t.Errorf("CreateSource called %d times across two starts, want 1", got)
	}
	if got := len(fake.createSubscriptionCalls); got != 1 {
		t.Errorf("CreateSubscription called %d times across two starts, want 1", got)
	}
}

func TestEnsureCreatedSourceCarriesTheShellConfigurationIntervalAndLabels(t *testing.T) {
	fake := &fakeClient{}

	if _, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(fake.createSourceCalls) != 1 {
		t.Fatalf("CreateSource called %d times, want 1", len(fake.createSourceCalls))
	}
	input := fake.createSourceCalls[0]

	if input.ConnectorType != "shell" {
		t.Errorf("ConnectorType = %q, want %q", input.ConnectorType, "shell")
	}
	if want := int(app.FastSweepInterval.Seconds()); input.IntervalSeconds != want {
		t.Errorf("IntervalSeconds = %d, want %d (app.FastSweepInterval)", input.IntervalSeconds, want)
	}
	if input.Labels["localirs"] != "sweep" || input.Labels["sweep"] != "fast" {
		t.Errorf("Labels = %v, want localirs=sweep and sweep=fast", input.Labels)
	}

	var config shellSourceConfig
	if err := json.Unmarshal(input.Configuration, &config); err != nil {
		t.Fatalf("unmarshal source configuration: %v", err)
	}
	if config.Command != "sh" {
		t.Errorf("Command = %q, want %q", config.Command, "sh")
	}
	if len(config.Args) != 2 || config.Args[0] != "-c" || config.Args[1] != "/opt/localirs/playbooks/bin/run-sweep.sh fast" {
		t.Errorf("Args = %v, want [-c \"/opt/localirs/playbooks/bin/run-sweep.sh fast\"]", config.Args)
	}
	if config.TimeoutSeconds != sourceTimeoutSeconds {
		t.Errorf("TimeoutSeconds = %d, want %d", config.TimeoutSeconds, sourceTimeoutSeconds)
	}
	if config.TimeoutSeconds >= input.IntervalSeconds {
		t.Errorf("TimeoutSeconds (%d) must be less than IntervalSeconds (%d), or Paimon rejects the source", config.TimeoutSeconds, input.IntervalSeconds)
	}
}

func TestEnsureFiltersTheSubscriptionToTheCreatedSource(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(fake.createSubscriptionCalls) != 1 {
		t.Fatalf("CreateSubscription called %d times, want 1", len(fake.createSubscriptionCalls))
	}
	input := fake.createSubscriptionCalls[0]

	if input.SourceID == nil {
		t.Fatal("SourceID = nil, want it filtered to the created source")
	}
	if *input.SourceID != result.SourceID.String() {
		t.Errorf("SourceID = %q, want %q", *input.SourceID, result.SourceID.String())
	}
	if len(input.Events) != 1 || input.Events[0] != "dataset.discovered" {
		t.Errorf("Events = %v, want [dataset.discovered]", input.Events)
	}
	if input.URL != testWebhookURL {
		t.Errorf("URL = %q, want %q", input.URL, testWebhookURL)
	}
}

// TestEnsureCreatesASubscriptionWhenTheURLMatchesButTheEventDoesNot proves
// matchSubscription requires the event, not just the URL. Matching on URL
// alone would treat a subscription to some other event at LocalIRS's own
// address as already-registered, and Ensure would never create the
// dataset.discovered subscription LocalIRS actually needs.
func TestEnsureCreatesASubscriptionWhenTheURLMatchesButTheEventDoesNot(t *testing.T) {
	fake := &fakeClient{
		subscriptions: []paimon.Subscription{
			{ID: uuid.New(), URL: testWebhookURL, Events: []string{"dataset.other"}},
		},
	}

	if _, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(fake.createSubscriptionCalls) != 1 {
		t.Fatalf("CreateSubscription called %d times, want 1 -- a same-URL, different-event row must not suppress creation", len(fake.createSubscriptionCalls))
	}
}

// TestEnsureCreatesASubscriptionWhenTheEventMatchesButTheURLDoesNot proves
// matchSubscription requires the URL, not just the event. This is the case
// that matters most: matching on event alone would let LocalIRS adopt a
// stale subscription pointing at an old, unreachable address, decide
// registration was already done, create nothing, and then sit there
// healthy-looking while Paimon delivers into the void.
func TestEnsureCreatesASubscriptionWhenTheEventMatchesButTheURLDoesNot(t *testing.T) {
	fake := &fakeClient{
		subscriptions: []paimon.Subscription{
			{ID: uuid.New(), URL: "http://old-localirs-host:8090/webhooks/paimon", Events: []string{"dataset.discovered"}},
		},
	}

	if _, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(fake.createSubscriptionCalls) != 1 {
		t.Fatalf("CreateSubscription called %d times, want 1 -- a same-event, stale-URL row must not suppress creation", len(fake.createSubscriptionCalls))
	}
}

// TestEnsureCreatesASubscriptionWhenTheURLAndEventMatchButTheSourceIDDoesNot
// proves matchSubscription requires the source id, not just the URL and
// event. Without this, a subscription left over from a stale or unrelated
// source but sharing this LocalIRS's URL and event would read as "already
// registered": Ensure would report success and nothing would ever be
// delivered against the source it actually just created or found -- silent
// non-delivery.
func TestEnsureCreatesASubscriptionWhenTheURLAndEventMatchButTheSourceIDDoesNot(t *testing.T) {
	staleSourceID := uuid.New()
	fake := &fakeClient{
		subscriptions: []paimon.Subscription{
			{ID: uuid.New(), URL: testWebhookURL, Events: []string{"dataset.discovered"}, SourceID: &staleSourceID},
		},
	}

	if _, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(fake.createSubscriptionCalls) != 1 {
		t.Fatalf("CreateSubscription called %d times, want 1 -- a same-URL, same-event row for a different source must not suppress creation", len(fake.createSubscriptionCalls))
	}
}

func TestEnsureSendsSecretEnvWhenConfigured(t *testing.T) {
	fake := &fakeClient{}

	_, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL, SecretEnv: "PAIMON_LOCALIRS_WEBHOOK_SECRET"})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := fake.createSubscriptionCalls[0].SecretEnv; got != "PAIMON_LOCALIRS_WEBHOOK_SECRET" {
		t.Errorf("SecretEnv = %q, want %q", got, "PAIMON_LOCALIRS_WEBHOOK_SECRET")
	}
}

func TestEnsureOmitsSecretEnvWhenNotConfigured(t *testing.T) {
	fake := &fakeClient{}

	_, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := fake.createSubscriptionCalls[0].SecretEnv; got != "" {
		t.Errorf("SecretEnv = %q, want empty", got)
	}
}

func TestEnsureReturnsAPaimonFailureRatherThanSwallowingIt(t *testing.T) {
	wantErr := errors.New("connection refused")
	fake := &fakeClient{listSourcesErr: wantErr}

	_, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Ensure error = %v, want it to wrap %v", err, wantErr)
	}
	if len(fake.createSourceCalls) != 0 {
		t.Errorf("CreateSource called %d times after a list failure, want 0", len(fake.createSourceCalls))
	}
}

func TestEnsureOnA400NamesTheExecGateAndTheConfigurationAlternative(t *testing.T) {
	// Paimon's real 400 body is just its status text ({"error":"bad
	// request"}) -- it carries nothing that distinguishes an exec-connector
	// refusal from a rejected configuration, so this fake reproduces exactly
	// that: no distinguishing detail in the wrapped message.
	badRequestErr := fmt.Errorf("%w: POST /api/v1/sources returned 400: bad request", paimon.ErrUnexpectedStatus)
	fake := &fakeClient{createSourceErr: badRequestErr}

	_, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err == nil {
		t.Fatal("Ensure err = nil, want an error covering both plausible causes of a 400")
	}
	if !strings.Contains(err.Error(), "PAIMON_ENABLE_EXEC_CONNECTORS") {
		t.Errorf("error %q does not name PAIMON_ENABLE_EXEC_CONNECTORS", err.Error())
	}
	// The error must not narrow to a single asserted cause: Paimon gives
	// LocalIRS no way to tell an exec-gate refusal from a rejected
	// configuration apart, so naming only the gate would send an operator
	// to flip a setting that might not be the actual problem.
	if !strings.Contains(err.Error(), "configuration") {
		t.Errorf("error %q does not mention the configuration alternative", err.Error())
	}
	if !errors.Is(err, paimon.ErrUnexpectedStatus) {
		t.Errorf("error lost the underlying ErrUnexpectedStatus: %v", err)
	}
	if len(fake.createSubscriptionCalls) != 0 {
		t.Errorf("CreateSubscription called %d times after source creation failed, want 0", len(fake.createSubscriptionCalls))
	}
}

func TestEnsureRequiresAWebhookURL(t *testing.T) {
	fake := &fakeClient{}

	_, err := Ensure(context.Background(), fake, Options{})
	if err == nil {
		t.Fatal("Ensure err = nil, want an error for a missing WebhookURL")
	}
	if len(fake.createSourceCalls) != 0 || len(fake.listSourcesCalls) != 0 {
		t.Error("Ensure called Paimon before validating opts")
	}
}
