// Package bootstrap makes Paimon's configuration match what LocalIRS needs
// to collect both sweep cadences, and does so safely on every process start.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/app"
	"localirs/internal/paimon"
)

const connectorType = "shell"

// runSweepScript is the wrapper Task 10 commits at this path on ansibleBox.
// Paimon's shell connector invokes it under sh -c, and it prints the sweep
// document to stdout for Paimon to store byte-for-byte.
const runSweepScript = "/opt/localirs/playbooks/bin/run-sweep.sh"

// webhookEvent is the only event LocalIRS's webhook handler understands
// (internal/httpapi/server.go). Subscribing to anything else would register
// a delivery LocalIRS immediately ignores.
const webhookEvent = "dataset.discovered"

type sourceSpec struct {
	Sweep          string
	Name           string
	Interval       time.Duration
	TimeoutSeconds int
}

var sourceSpecs = []sourceSpec{
	{Sweep: "fast", Name: "localirs-fast-sweep", Interval: app.FastSweepInterval, TimeoutSeconds: 240},
	{Sweep: "slow", Name: "localirs-slow-sweep", Interval: app.SlowSweepInterval, TimeoutSeconds: 1800},
}

func init() {
	for _, spec := range sourceSpecs {
		// A future edit that brings a sweep interval at or below its fixed
		// timeout would make Paimon reject that source on every start, with no
		// hint why beyond a generic 400. Catching the invariant here fails
		// loudly as soon as it breaks instead of waiting for a restart.
		if spec.TimeoutSeconds >= int(spec.Interval.Seconds()) {
			panic(fmt.Sprintf("bootstrap: %s source timeout must be less than its interval", spec.Sweep))
		}
	}
}

// SourceAndSubscriptionAPI is the slice of *paimon.Client that Ensure needs.
// Declaring it here rather than depending on the concrete client is what
// lets the tests in this package fake Paimon's behavior directly instead of
// standing up an httptest.Server -- the wire shape is Task 6's concern, and
// is already tested there. *paimon.Client satisfies this interface
// structurally, with no adapter required.
type SourceAndSubscriptionAPI interface {
	CreateSource(ctx context.Context, input paimon.CreateSourceInput) (paimon.Source, error)
	ListSources(ctx context.Context, labels map[string]string) ([]paimon.Source, error)
	CreateSubscription(ctx context.Context, input paimon.CreateSubscriptionInput) (paimon.Subscription, error)
	ListSubscriptions(ctx context.Context) ([]paimon.Subscription, error)
}

// Options configures what Ensure registers with Paimon.
type Options struct {
	// WebhookURL is where Paimon should deliver dataset.discovered events:
	// this LocalIRS instance's own /webhooks/paimon endpoint, reachable from
	// wherever Paimon runs. It has no default -- guessing wrong here would
	// register a subscription that silently never delivers.
	WebhookURL string
	// SecretEnv names the environment variable on Paimon's own host holding
	// the webhook secret, mirroring app.Config's PaimonWebhookSecretEnv.
	// Empty means the subscription is registered for unauthenticated
	// delivery, which Paimon supports on a trusted network.
	SecretEnv string
}

// Result reports what Ensure found or created, so the caller can log which
// start actually did the registration work rather than every start looking
// identical in the logs.
type Result struct {
	Sources       map[string]uuid.UUID
	Subscriptions map[string]uuid.UUID
}

// shellSourceConfig is the shell connector's configuration document. A
// struct here, marshaled below, rather than a hand-built JSON string, so a
// field rename or type mistake is a compile error instead of a runtime 400
// from Paimon.
type shellSourceConfig struct {
	Command        string   `json:"command"`
	Args           []string `json:"args"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// Ensure makes Paimon's configuration match what LocalIRS needs, and is safe
// to run on every start.
//
// Matching is by label for the source and by URL plus event for the
// subscription, rather than by a stored id: LocalIRS's database can be
// rebuilt from scratch while Paimon keeps its rows, and an id remembered
// locally would be wrong exactly then. Labels are what Paimon offers for
// this, and it is what they are for.
func Ensure(ctx context.Context, client SourceAndSubscriptionAPI, opts Options) (Result, error) {
	if strings.TrimSpace(opts.WebhookURL) == "" {
		return Result{}, fmt.Errorf("bootstrap: WebhookURL is required")
	}

	sourceIDs := make(map[string]uuid.UUID, len(sourceSpecs))
	subscriptionIDs := make(map[string]uuid.UUID, len(sourceSpecs))
	for _, spec := range sourceSpecs {
		source, _, err := ensureSource(ctx, client, spec)
		if err != nil {
			return Result{}, err
		}
		sourceIDs[spec.Sweep] = source.ID

		subscription, _, err := ensureSubscription(ctx, client, source.ID, opts)
		if err != nil {
			return Result{}, err
		}
		subscriptionIDs[spec.Sweep] = subscription.ID
	}

	return Result{
		Sources:       copyUUIDMap(sourceIDs),
		Subscriptions: copyUUIDMap(subscriptionIDs),
	}, nil
}

// ensureSource finds the source Ensure already registered, or creates it.
// ListSources is trusted to filter by label server-side (its own doc
// comment says so), so any row it returns for this sweep's labels is a
// match -- there is deliberately no second, client-side label check
// duplicating what the request already asked Paimon to do.
func ensureSource(ctx context.Context, client SourceAndSubscriptionAPI, spec sourceSpec) (paimon.Source, bool, error) {
	labels := sourceLabels(spec.Sweep)
	existing, err := client.ListSources(ctx, labels)
	if err != nil {
		return paimon.Source{}, false, fmt.Errorf("list sources: %w", err)
	}
	if len(existing) > 0 {
		return existing[0], false, nil
	}

	config, err := json.Marshal(shellSourceConfig{
		Command:        "sh",
		Args:           []string{"-c", runSweepScript + " " + spec.Sweep},
		TimeoutSeconds: spec.TimeoutSeconds,
	})
	if err != nil {
		return paimon.Source{}, false, fmt.Errorf("encode shell source configuration: %w", err)
	}

	source, err := client.CreateSource(ctx, paimon.CreateSourceInput{
		Name:            spec.Name,
		ConnectorType:   connectorType,
		Configuration:   config,
		IntervalSeconds: int(spec.Interval.Seconds()),
		Labels:          labels,
	})
	if err != nil {
		if isSourceCreationBadRequest(err) {
			// Paimon answers both a refused exec connector and an invalid
			// configuration with a bare 400 whose body is only the status
			// text, so these two cases are byte-identical on the wire and
			// LocalIRS cannot tell them apart. Naming the likelier cause
			// while admitting the other beats asserting one and sending an
			// operator to change a setting that was never the problem.
			return paimon.Source{}, false, fmt.Errorf("paimon refused the %s sweep source with 400; for a shell source this is usually PAIMON_ENABLE_EXEC_CONNECTORS=false on Paimon, but it can also mean the source configuration was rejected -- paimon returns no detail that distinguishes them: %w", spec.Sweep, err)
		}
		return paimon.Source{}, false, fmt.Errorf("create source: %w", err)
	}
	return source, true, nil
}

// ensureSubscription finds the subscription Ensure already registered, or
// creates one filtered to sourceID. Unlike ListSources, ListSubscriptions
// takes no filter -- it returns every subscription in Paimon, including
// ones for datasets LocalIRS has nothing to do with -- so the URL-plus-event
// match happens here, client-side, rather than being delegated to the call.
func ensureSubscription(ctx context.Context, client SourceAndSubscriptionAPI, sourceID uuid.UUID, opts Options) (paimon.Subscription, bool, error) {
	existing, err := client.ListSubscriptions(ctx)
	if err != nil {
		return paimon.Subscription{}, false, fmt.Errorf("list subscriptions: %w", err)
	}
	if subscription, ok := matchSubscription(existing, sourceID, opts.WebhookURL); ok {
		return subscription, false, nil
	}

	sourceIDValue := sourceID.String()
	subscription, err := client.CreateSubscription(ctx, paimon.CreateSubscriptionInput{
		URL:       opts.WebhookURL,
		Events:    []string{webhookEvent},
		SourceID:  &sourceIDValue,
		SecretEnv: opts.SecretEnv,
	})
	if err != nil {
		return paimon.Subscription{}, false, fmt.Errorf("create subscription: %w", err)
	}
	return subscription, true, nil
}

// matchSubscription requires the URL, the event, AND the source id to agree.
// SourceID is checked even though the client already decodes it and Ensure
// always creates a subscription filtered to LocalIRS's own source: without
// this check, a subscription filtered to some OTHER, possibly stale source
// but sharing this LocalIRS's URL and event would read as "found", Ensure
// would log success, and nothing would ever be delivered against the
// current source -- silent non-delivery, which is exactly the failure mode
// this codebase exists to prevent.
func matchSubscription(subscriptions []paimon.Subscription, sourceID uuid.UUID, webhookURL string) (paimon.Subscription, bool) {
	for _, subscription := range subscriptions {
		if subscription.URL != webhookURL {
			continue
		}
		if subscription.SourceID == nil || *subscription.SourceID != sourceID {
			continue
		}
		for _, event := range subscription.Events {
			if event == webhookEvent {
				return subscription, true
			}
		}
	}
	return paimon.Subscription{}, false
}

func sourceLabels(sweep string) map[string]string {
	return map[string]string{"localirs": "sweep", "role": "audit", "sweep": sweep}
}

func copyUUIDMap(input map[string]uuid.UUID) map[string]uuid.UUID {
	out := make(map[string]uuid.UUID, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

// isSourceCreationBadRequest recognizes a 400 specifically from the
// CreateSource call, rather than treating every error alike. It does NOT
// assert a single cause: Paimon's error body for a 400 is just its status
// text, with nothing distinguishing an exec-connector-gate refusal from a
// rejected configuration, so the caller names both rather than guessing.
func isSourceCreationBadRequest(err error) bool {
	return errors.Is(err, paimon.ErrUnexpectedStatus) && strings.Contains(err.Error(), "returned 400")
}
