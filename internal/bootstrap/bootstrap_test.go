package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"localirs/internal/app"
	"localirs/internal/paimon"
)

const testWebhookURL = "http://localirs.lan:8090/webhooks/paimon"

type expectedSourceSpec struct {
	Sweep           string
	Name            string
	IntervalSeconds int
	TimeoutSeconds  int
}

var expectedSourceSpecs = []expectedSourceSpec{
	{
		Sweep:           "fast",
		Name:            "localirs-fast-sweep",
		IntervalSeconds: int(app.FastSweepInterval.Seconds()),
		TimeoutSeconds:  240,
	},
	{
		Sweep:           "slow",
		Name:            "localirs-slow-sweep",
		IntervalSeconds: int(app.SlowSweepInterval.Seconds()),
		TimeoutSeconds:  1800,
	},
}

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

func TestEnsureCreatesTheSourcesAndSubscriptionsOnFirstStart(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	assertResultKeys(t, result.Sources, "result.Sources")
	assertResultKeys(t, result.Subscriptions, "result.Subscriptions")
	assertCreatedSourcesMatchSpecs(t, fake.createSourceCalls)
	assertCreatedSubscriptionsMatchResults(t, fake.createSubscriptionCalls, result, "")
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

	fastSourceID := first.Sources["fast"]
	fastSubscriptionID := first.Subscriptions["fast"]
	first.Sources["fast"] = uuid.Nil
	first.Subscriptions["fast"] = uuid.Nil

	assertResultKeys(t, second.Sources, "second.Sources")
	assertResultKeys(t, second.Subscriptions, "second.Subscriptions")
	if second.Sources["fast"] != fastSourceID {
		t.Errorf("second Ensure matched fast source %s, want %s", second.Sources["fast"], fastSourceID)
	}
	if second.Subscriptions["fast"] != fastSubscriptionID {
		t.Errorf("second Ensure matched fast subscription %s, want %s", second.Subscriptions["fast"], fastSubscriptionID)
	}
	for _, spec := range expectedSourceSpecs {
		if second.Sources[spec.Sweep] != fake.sourcesForSweep(spec.Sweep).ID {
			t.Errorf("second Ensure matched %s source %s, want %s", spec.Sweep, second.Sources[spec.Sweep], fake.sourcesForSweep(spec.Sweep).ID)
		}
		if second.Subscriptions[spec.Sweep] != fake.subscriptionForSource(fake.sourcesForSweep(spec.Sweep).ID).ID {
			t.Errorf("second Ensure matched %s subscription %s, want %s", spec.Sweep, second.Subscriptions[spec.Sweep], fake.subscriptionForSource(fake.sourcesForSweep(spec.Sweep).ID).ID)
		}
	}
	if got := len(fake.createSourceCalls); got != 2 {
		t.Errorf("CreateSource called %d times across two starts, want 2", got)
	}
	if got := len(fake.createSubscriptionCalls); got != 2 {
		t.Errorf("CreateSubscription called %d times across two starts, want 2", got)
	}
}

func TestEnsureCreatedSourcesCarryTheirShellConfigurationIntervalAndLabels(t *testing.T) {
	fake := &fakeClient{}

	if _, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	assertCreatedSourcesMatchSpecs(t, fake.createSourceCalls)
}

func TestEnsureFiltersSubscriptionsToTheirCreatedSources(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	assertCreatedSubscriptionsMatchResults(t, fake.createSubscriptionCalls, result, "")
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
	if len(fake.createSubscriptionCalls) != 2 {
		t.Fatalf("CreateSubscription called %d times, want 2 -- a same-URL, different-event row must not suppress creation for either sweep", len(fake.createSubscriptionCalls))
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
	if len(fake.createSubscriptionCalls) != 2 {
		t.Fatalf("CreateSubscription called %d times, want 2 -- a same-event, stale-URL row must not suppress creation for either sweep", len(fake.createSubscriptionCalls))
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
	if len(fake.createSubscriptionCalls) != 2 {
		t.Fatalf("CreateSubscription called %d times, want 2 -- a same-URL, same-event row for a different source must not suppress creation for either sweep", len(fake.createSubscriptionCalls))
	}
}

func TestEnsureSendsSecretEnvWhenConfigured(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL, SecretEnv: "PAIMON_LOCALIRS_WEBHOOK_SECRET"})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	assertCreatedSubscriptionsMatchResults(t, fake.createSubscriptionCalls, result, "PAIMON_LOCALIRS_WEBHOOK_SECRET")
}

func TestEnsureOmitsSecretEnvWhenNotConfigured(t *testing.T) {
	fake := &fakeClient{}

	result, err := Ensure(context.Background(), fake, Options{WebhookURL: testWebhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	assertCreatedSubscriptionsMatchResults(t, fake.createSubscriptionCalls, result, "")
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

func (f *fakeClient) sourcesForSweep(sweep string) paimon.Source {
	for _, source := range f.sources {
		if source.Labels["sweep"] == sweep {
			return source
		}
	}
	return paimon.Source{}
}

func (f *fakeClient) subscriptionForSource(sourceID uuid.UUID) paimon.Subscription {
	for _, subscription := range f.subscriptions {
		if subscription.SourceID != nil && *subscription.SourceID == sourceID {
			return subscription
		}
	}
	return paimon.Subscription{}
}

func assertResultKeys(t *testing.T, got map[string]uuid.UUID, name string) {
	t.Helper()
	if len(got) != len(expectedSourceSpecs) {
		t.Fatalf("%s has %d entries, want %d", name, len(got), len(expectedSourceSpecs))
	}
	keys := make([]string, 0, len(got))
	for key, id := range got {
		keys = append(keys, key)
		if id == uuid.Nil {
			t.Fatalf("%s[%q] = uuid.Nil, want a created or found ID", name, key)
		}
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"fast", "slow"}) {
		t.Fatalf("%s keys = %v, want [fast slow]", name, keys)
	}
}

func assertCreatedSourcesMatchSpecs(t *testing.T, calls []paimon.CreateSourceInput) {
	t.Helper()
	if len(calls) != len(expectedSourceSpecs) {
		t.Fatalf("CreateSource called %d times, want %d", len(calls), len(expectedSourceSpecs))
	}

	for _, spec := range expectedSourceSpecs {
		input, ok := createdSourceCallBySweep(t, calls)[spec.Sweep]
		if !ok {
			t.Fatalf("CreateSource never registered the %s sweep", spec.Sweep)
		}
		if input.Name != spec.Name {
			t.Errorf("%s source Name = %q, want %q", spec.Sweep, input.Name, spec.Name)
		}
		if input.ConnectorType != "shell" {
			t.Errorf("%s source ConnectorType = %q, want %q", spec.Sweep, input.ConnectorType, "shell")
		}
		if input.IntervalSeconds != spec.IntervalSeconds {
			t.Errorf("%s source IntervalSeconds = %d, want %d", spec.Sweep, input.IntervalSeconds, spec.IntervalSeconds)
		}
		if got := input.Labels["localirs"]; got != "sweep" {
			t.Errorf("%s source Labels[localirs] = %q, want %q", spec.Sweep, got, "sweep")
		}
		if got := input.Labels["role"]; got != "audit" {
			t.Errorf("%s source Labels[role] = %q, want %q", spec.Sweep, got, "audit")
		}
		if got := input.Labels["sweep"]; got != spec.Sweep {
			t.Errorf("%s source Labels[sweep] = %q, want %q", spec.Sweep, got, spec.Sweep)
		}

		var config shellSourceConfig
		if err := json.Unmarshal(input.Configuration, &config); err != nil {
			t.Fatalf("%s source config unmarshal: %v", spec.Sweep, err)
		}
		if config.Command != "sh" {
			t.Errorf("%s source Command = %q, want %q", spec.Sweep, config.Command, "sh")
		}
		wantArgs := []string{"-c", "/opt/localirs/playbooks/bin/run-sweep.sh " + spec.Sweep}
		if !slices.Equal(config.Args, wantArgs) {
			t.Errorf("%s source Args = %v, want %v", spec.Sweep, config.Args, wantArgs)
		}
		if config.TimeoutSeconds != spec.TimeoutSeconds {
			t.Errorf("%s source TimeoutSeconds = %d, want %d", spec.Sweep, config.TimeoutSeconds, spec.TimeoutSeconds)
		}
		if config.TimeoutSeconds >= input.IntervalSeconds {
			t.Errorf("%s source TimeoutSeconds (%d) must be less than IntervalSeconds (%d)", spec.Sweep, config.TimeoutSeconds, input.IntervalSeconds)
		}
	}
}

func createdSourceCallBySweep(t *testing.T, calls []paimon.CreateSourceInput) map[string]paimon.CreateSourceInput {
	t.Helper()
	bySweep := make(map[string]paimon.CreateSourceInput, len(calls))
	for _, input := range calls {
		sweep := input.Labels["sweep"]
		if _, exists := bySweep[sweep]; exists {
			t.Fatalf("CreateSource registered duplicate sweep %q", sweep)
		}
		bySweep[sweep] = input
	}
	return bySweep
}

func assertCreatedSubscriptionsMatchResults(t *testing.T, calls []paimon.CreateSubscriptionInput, result Result, wantSecretEnv string) {
	t.Helper()
	if len(calls) != len(expectedSourceSpecs) {
		t.Fatalf("CreateSubscription called %d times, want %d", len(calls), len(expectedSourceSpecs))
	}

	seenSourceIDs := make(map[string]bool, len(calls))
	for _, input := range calls {
		if input.SourceID == nil {
			t.Fatal("CreateSubscription SourceID = nil, want a source-filtered subscription")
		}
		if input.URL != testWebhookURL {
			t.Errorf("CreateSubscription URL = %q, want %q", input.URL, testWebhookURL)
		}
		if !slices.Equal(input.Events, []string{"dataset.discovered"}) {
			t.Errorf("CreateSubscription Events = %v, want [dataset.discovered]", input.Events)
		}
		if input.SecretEnv != wantSecretEnv {
			t.Errorf("CreateSubscription SecretEnv = %q, want %q", input.SecretEnv, wantSecretEnv)
		}

		sourceID, err := uuid.Parse(*input.SourceID)
		if err != nil {
			t.Fatalf("CreateSubscription SourceID %q does not parse: %v", *input.SourceID, err)
		}

		matchedSweep := ""
		for _, spec := range expectedSourceSpecs {
			if result.Sources[spec.Sweep] == sourceID {
				matchedSweep = spec.Sweep
				break
			}
		}
		if matchedSweep == "" {
			t.Fatalf("CreateSubscription source %s does not match any result.Sources entry", sourceID)
		}
		if seenSourceIDs[matchedSweep] {
			t.Fatalf("CreateSubscription duplicated source binding for sweep %q", matchedSweep)
		}
		seenSourceIDs[matchedSweep] = true
	}

	if len(seenSourceIDs) != len(expectedSourceSpecs) {
		t.Fatalf("CreateSubscription covered %d sweeps, want %d", len(seenSourceIDs), len(expectedSourceSpecs))
	}
}
