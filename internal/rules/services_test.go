package rules

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

type fixedRestarts map[uuid.UUID]map[string]int

func (f fixedRestarts) ContainerRestartCounts(context.Context, []uuid.UUID) (map[uuid.UUID]map[string]int, error) {
	return f, nil
}

var webHost = uuid.MustParse("22222222-2222-2222-2222-222222222222")

func watch(name string, containers, units []string) alerts.Service {
	return alerts.Service{Name: name, Machine: "web1", Containers: containers, Units: units, Alert: true}
}

// serviceFindings evaluates one fast sweep of web1 and returns the
// service_down findings by subject, and the names kept open.
func serviceFindings(t *testing.T, item finding.HostInput, previous map[string]int, services ...alerts.Service) (map[string]finding.Observation, []string, bool) {
	t.Helper()
	service := NewService(fixedRestarts{webHost: previous}).WithServices(services)
	batch, err := service.Evaluate(context.Background(), finding.Input{Sweep: "fast", Hosts: []finding.HostInput{item}})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]finding.Observation{}
	for _, o := range batch.Observations {
		if o.Check == finding.CheckServiceDown {
			found[o.Subject] = o
		}
	}
	for _, c := range batch.Coverage {
		if c.Check == finding.CheckServiceDown {
			return found, c.KeepPrefixes, true
		}
	}
	return found, nil, false
}

func TestContainersOfAService(t *testing.T) {
	for name, tc := range map[string]struct {
		containers string
		previous   map[string]int
		state      string
	}{
		"running":             {`[{"name":"app","state":"running","health":"healthy"}]`, nil, ""},
		"starting up":         {`[{"name":"app","state":"running","health":"starting"}]`, nil, ""},
		"gone":                {`[{"name":"other","state":"running"}]`, nil, "does not exist"},
		"no docker":           {`{"applicable":false}`, nil, "does not exist"},
		"stopped":             {`[{"name":"app","state":"exited","exit_code":137}]`, nil, "has stopped (exit code 137)"},
		"stopped cleanly":     {`[{"name":"app","state":"exited","exit_code":0}]`, nil, "has stopped (exit code 0)"},
		"paused":              {`[{"name":"app","state":"paused"}]`, nil, `is not running (Docker calls it "paused")`},
		"unhealthy":           {`[{"name":"app","state":"running","health":"unhealthy"}]`, nil, "is running but fails its own health check"},
		"restarting":          {`[{"name":"app","state":"restarting"}]`, nil, "keeps crashing and restarting"},
		"caught up in a loop": {`[{"name":"app","state":"running","restart_count":9}]`, map[string]int{"app": 5}, "keeps crashing and restarting"},
		"restarted once":      {`[{"name":"app","state":"running","restart_count":6}]`, map[string]int{"app": 5}, ""},
		"put to sleep":        {`[{"name":"app","state":"exited","sablier":true}]`, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			item := reachableHost(webHost, "web1", map[string]finding.CheckInput{finding.CheckContainerState: check(finding.StatusOK, tc.containers, "")})
			found, _, covered := serviceFindings(t, item, tc.previous, watch("App", []string{"app"}, nil))
			if !covered {
				t.Fatal("the check is not covered, so the finding could never resolve")
			}
			if tc.state == "" {
				if len(found) != 0 {
					t.Fatalf("unexpected findings: %v", found)
				}
				return
			}
			var ev struct{ Problems []serviceProblem }
			if err := json.Unmarshal(found["App"].Evidence, &ev); err != nil {
				t.Fatalf("findings = %v: %v", found, err)
			}
			if want := []serviceProblem{{LookFor: "container app", State: tc.state}}; !reflect.DeepEqual(ev.Problems, want) || found["App"].Severity != finding.SeverityCritical {
				t.Fatalf("problems = %+v (%s), want %+v", ev.Problems, found["App"].Severity, want)
			}
		})
	}
}

func TestUnitsOfAService(t *testing.T) {
	for name, tc := range map[string]struct {
		unit, state string
	}{
		"oneshot that stays active": {`{"unit":"wg.service","load":"loaded","active":"active","sub":"exited"}`, ""},
		"failed":                    {`{"unit":"wg.service","load":"loaded","active":"failed","sub":"failed"}`, "has failed"},
		"stopped":                   {`{"unit":"wg.service","load":"loaded","active":"inactive","sub":"dead"}`, `is not running (systemd calls it "inactive")`},
		"crash loop":                {`{"unit":"wg.service","load":"loaded","active":"activating","sub":"auto-restart"}`, "is trying to start"},
		"unknown":                   {`{"unit":"wg.service","load":"not-found","active":"inactive","sub":"dead"}`, "does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			item := reachableHost(webHost, "web1", map[string]finding.CheckInput{finding.CheckServiceUnits: check(finding.StatusOK, "["+tc.unit+"]", "")})
			found, _, _ := serviceFindings(t, item, nil, watch("VPN", nil, []string{"wg.service"}))
			if got := found["VPN"]; (tc.state == "") != (got.Subject == "") {
				t.Fatalf("findings = %v, want state %q", found, tc.state)
			} else if tc.state != "" {
				var ev struct{ Problems []serviceProblem }
				if err := json.Unmarshal(got.Evidence, &ev); err != nil || len(ev.Problems) != 1 || ev.Problems[0].State != tc.state {
					t.Fatalf("evidence = %s, want state %q", got.Evidence, tc.state)
				}
			}
		})
	}
}

func TestAServiceThatCannotBeSeenIsNeitherUpNorDown(t *testing.T) {
	item := reachableHost(webHost, "web1", map[string]finding.CheckInput{
		finding.CheckContainerState: check(finding.StatusUnavailable, `null`, "docker timed out"),
		finding.CheckServiceUnits:   check(finding.StatusOK, `[{"unit":"ok.service","load":"loaded","active":"active"}]`, ""),
	})
	found, keep, _ := serviceFindings(t, item, nil, watch("App", []string{"app"}, nil), watch("Unit", nil, []string{"ok.service"}))
	blind, ok := found[finding.UnavailableSubject]
	if !ok || len(found) != 1 || blind.Severity != finding.SeverityWarning {
		t.Fatalf("findings = %v, want one warning that the host cannot be checked", found)
	}
	if !reflect.DeepEqual(keep, []string{"App"}) {
		t.Fatalf("kept = %v, want the unseen service's finding kept as it is", keep)
	}
}

func TestAnUnreachableHostSaysNothingAboutItsServices(t *testing.T) {
	item := reachableHost(webHost, "web1", nil)
	item.Reachable = false
	found, _, covered := serviceFindings(t, item, nil, watch("App", []string{"app"}, nil))
	if len(found) != 0 || covered {
		t.Fatalf("findings = %v, covered = %v, want neither", found, covered)
	}
}

func TestAServiceTakenOffTheListIsStillCovered(t *testing.T) {
	item := reachableHost(webHost, "web1", map[string]finding.CheckInput{finding.CheckContainerState: check(finding.StatusOK, `[]`, "")})
	if found, _, covered := serviceFindings(t, item, nil); len(found) != 0 || !covered {
		t.Fatalf("findings = %v, covered = %v: an old finding would stay open for ever", found, covered)
	}
}

func TestAContainerStoppedOnPurposeIsNoFindingUntilItRuns(t *testing.T) {
	service := NewService(fixedRestarts{}).WithStopped(map[string][]string{"web1": {"old", "sick"}, "web2": {"broken"}})
	batch, err := service.Evaluate(context.Background(), finding.Input{Sweep: "fast", Hosts: []finding.HostInput{
		reachableHost(webHost, "web1", map[string]finding.CheckInput{
			finding.CheckContainerState: check(finding.StatusOK, `[
				{"name":"old","state":"exited","exit_code":143,"health":"unhealthy"},
				{"name":"sick","state":"running","health":"unhealthy"},
				{"name":"broken","state":"exited","exit_code":1}
			]`, ""),
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range batch.Observations {
		if o.Check == finding.CheckContainerState {
			got = append(got, o.Subject)
		}
	}
	if want := []string{"sick:health", "broken:exit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("findings = %v, want %v", got, want)
	}
}
