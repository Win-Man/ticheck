package cmd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Win-Man/ticheck/config"
	log "github.com/sirupsen/logrus"
)

// pdFixture holds the payloads of a dr-auto-sync capable PD, keyed by the path
// the check requests.
type pdFixture struct {
	configPath   string
	configBody   string
	rulesBody    string
	rulesStatus  int
	storesBody   string
	statusBody   string
	membersBody  string
	membersCode  int
	storesCode   int
	requestsSeen []string
}

func defaultPDFixture() *pdFixture {
	return &pdFixture{
		configPath: PDAPI_CONFIG,
		configBody: `{
  "replication": {"location-labels": "zone,host", "max-replicas": 3},
  "replication-mode": {
    "replication-mode": "dr-auto-sync",
    "dr-auto-sync": {"label-key": "zone", "primary": "zone1", "dr": "zone2", "wait-store-timeout": "1m0s"}
  }
}`,
		rulesStatus: http.StatusOK,
		rulesBody: `[
  {"group_id":"pd","id":"voter","index":0,"role":"voter","count":2,
   "label_constraints":[{"key":"zone","op":"in","values":["zone1"]}]},
  {"group_id":"pd","id":"dr","index":1,"role":"dr","count":1,
   "label_constraints":[{"key":"zone","op":"in","values":["zone2"]}]}
]`,
		storesBody: `{
  "count": 2,
  "stores": [
    {"store": {"id": 1, "address": "10.0.0.2:20160",
               "labels": [{"key": "zone", "value": "zone2"}, {"key": "host", "value": "h2"}]},
     "status": {"leader_count": 40, "region_count": 100}},
    {"store": {"id": 2, "address": "10.0.0.1:20160",
               "labels": [{"key": "zone", "value": "zone1"}, {"key": "host", "value": "h1"}]},
     "status": {"leader_count": 60, "region_count": 100}}
  ]
}`,
		statusBody:  `{"mode": "dr-auto-sync", "dr-auto-sync": {"label_key": "zone", "state": "sync"}}`,
		membersBody: `{"members": [{"client_urls": ["http://10.0.0.1:2379"], "leader_priority": 0}], "leader": {"client_urls": ["http://10.0.0.1:2379"]}}`,
	}
}

// serve starts a PD stand-in that answers every endpoint the check uses.
func (f *pdFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requestsSeen = append(f.requestsSeen, r.URL.Path)
		switch r.URL.Path {
		case PDAPI_CONFIG:
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, f.configBody)
		case PDAPI_STORE:
			code := f.storesCode
			if code == 0 {
				code = http.StatusOK
			}
			w.WriteHeader(code)
			fmt.Fprint(w, f.storesBody)
		case PDAPI_PLACEMENTRULES:
			code := f.rulesStatus
			if code == 0 {
				code = http.StatusOK
			}
			w.WriteHeader(code)
			fmt.Fprint(w, f.rulesBody)
		case PDAPI_DRSTATUS:
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, f.statusBody)
		case PDAPI_PDMEMBERS:
			code := f.membersCode
			if code == 0 {
				code = http.StatusOK
			}
			w.WriteHeader(code)
			fmt.Fprint(w, f.membersBody)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// addr strips the scheme, because the check builds its own http:// URLs.
func addr(srv *httptest.Server) string {
	return strings.TrimPrefix(srv.URL, "http://")
}

// captureStdout runs fn with os.Stdout redirected into a pipe and returns what
// it printed. The report goes to stdout, so this is how a regression in the
// output path is caught.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()

	runErr := fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	return string(out), runErr
}

// TestFetchPlacementRulesDisabled is the regression test for the incident where
// dr-check printed nothing at all: PD answers 412 on /config/rules whenever
// enable-placement-rules is false, and that used to abort the whole report.
func TestFetchPlacementRulesDisabled(t *testing.T) {
	f := defaultPDFixture()
	f.rulesStatus = http.StatusPreconditionFailed
	f.rulesBody = `"placement rules feature is disabled"`
	srv := f.serve(t)

	rules, err := fetchPlacementRules(addr(srv))
	if !errors.Is(err, errPlacementDisabled) {
		t.Fatalf("expected errPlacementDisabled, got %v", err)
	}
	if rules != nil {
		t.Fatalf("expected no rules, got %v", rules)
	}
}

func TestFetchPlacementRulesOK(t *testing.T) {
	srv := defaultPDFixture().serve(t)

	rules, err := fetchPlacementRules(addr(srv))
	if err != nil {
		t.Fatalf("fetchPlacementRules: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rules))
	}
	if rules[1].Role != "dr" || len(rules[1].LabelConstraints) != 1 {
		t.Fatalf("unexpected second rule: %+v", rules[1])
	}
	if got := rules[1].LabelConstraints[0].Values; len(got) != 1 || got[0] != "zone2" {
		t.Fatalf("unexpected constraint values: %v", got)
	}
}

// A 412 is the only status treated as "feature switched off"; anything else has
// to surface the status code and PD's reason in the message.
func TestFetchPlacementRulesServerError(t *testing.T) {
	f := defaultPDFixture()
	f.rulesStatus = http.StatusInternalServerError
	f.rulesBody = `"rule manager is not initialized"`
	srv := f.serve(t)

	_, err := fetchPlacementRules(addr(srv))
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, errPlacementDisabled) {
		t.Fatalf("500 must not be mistaken for disabled placement rules: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "500") || !strings.Contains(msg, "rule manager is not initialized") {
		t.Fatalf("error should carry status and reason, got %q", msg)
	}
}

func TestGetDRState(t *testing.T) {
	srv := defaultPDFixture().serve(t)

	state, err := getDRState(addr(srv))
	if err != nil {
		t.Fatalf("getDRState: %v", err)
	}
	if state != "sync" {
		t.Fatalf("expected state sync, got %q", state)
	}
}

func TestGetDRStateFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `"not found"`)
	}))
	defer srv.Close()

	if _, err := getDRState(addr(srv)); err == nil {
		t.Fatal("expected an error for a 404 status endpoint")
	}
}

func TestGetPDMembers(t *testing.T) {
	srv := defaultPDFixture().serve(t)

	members, err := getPDMembers(addr(srv))
	if err != nil {
		t.Fatalf("getPDMembers: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("expected 1 member, got %v", members)
	}
	if !strings.Contains(members[0], "| Leader") {
		t.Fatalf("expected the leader marker, got %q", members[0])
	}
}

func TestGetPDMembersWithoutLeader(t *testing.T) {
	f := defaultPDFixture()
	// A PD cluster in the middle of an election reports no leader at all.
	f.membersBody = `{"members": [{"client_urls": ["http://10.0.0.1:2379"]}, {"client_urls": []}], "leader": null}`
	srv := f.serve(t)

	members, err := getPDMembers(addr(srv))
	if err != nil {
		t.Fatalf("getPDMembers: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("expected the member without client-urls to be skipped, got %v", members)
	}
	if strings.Contains(members[0], "Leader") {
		t.Fatalf("no leader is known, so none should be marked: %q", members[0])
	}
}

// TestExecuteDRCheckDisabledPlacementRules runs the whole command against a PD
// that has placement rules switched off and asserts the report is still
// produced on stdout instead of the process dying silently.
func TestExecuteDRCheckDisabledPlacementRules(t *testing.T) {
	log.SetOutput(io.Discard)

	f := defaultPDFixture()
	f.rulesStatus = http.StatusPreconditionFailed
	f.rulesBody = `"placement rules feature is disabled"`
	srv := f.serve(t)

	cfg := config.DRCheckConfig{DRCfg: config.DRConfig{PDAddr: addr(srv)}}
	out, err := captureStdout(t, func() error { return executeDRCheck(cfg) })
	if err != nil {
		t.Fatalf("executeDRCheck returned an error: %v", err)
	}

	for _, want := range []string{
		"10.0.0.1:20160",
		"10.0.0.2:20160",
		"TiDB Cluster replication mode is [dr-auto-sync]",
		"DR_AUTO_SYNC State is [sync]",
		"Primary label is [zone = zone1]",
		"10.0.0.1:2379(priority:  0) | Leader",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report is missing %q\n--- report ---\n%s", want, out)
		}
	}
	// The Role column cannot be filled without placement rules, but the rows must
	// still be there: 2 store rows plus header and separator borders.
	if !strings.Contains(out, "zone1") || !strings.Contains(out, "zone2") {
		t.Fatalf("store rows lost their location labels\n--- report ---\n%s", out)
	}
}

// TestExecuteDRCheckReportsMissingConfigEndpoint makes sure a PD that cannot
// serve /config still fails loudly with the status code and reason, instead of
// exiting 1 with an empty stdout and a line buried in the log file.
func TestExecuteDRCheckReportsMissingConfigEndpoint(t *testing.T) {
	log.SetOutput(io.Discard)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `"pd is not ready"`)
	}))
	defer srv.Close()

	cfg := config.DRCheckConfig{DRCfg: config.DRConfig{PDAddr: addr(srv)}}
	_, err := captureStdout(t, func() error { return executeDRCheck(cfg) })
	if err == nil {
		t.Fatal("expected an error when PD cannot serve its config")
	}
	msg := err.Error()
	if !strings.Contains(msg, "503") || !strings.Contains(msg, "pd is not ready") {
		t.Fatalf("error should carry status and reason, got %q", msg)
	}
}

func TestPDReason(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"json string", `"placement rules feature is disabled"`, "placement rules feature is disabled"},
		{"plain text", "placement rules feature is disabled\n", "placement rules feature is disabled"},
		{"empty", "", ""},
		{"json object", `{"error":"boom"}`, `{"error":"boom"}`},
		{"multiline", "first line\nsecond line", "first line"},
	}
	for _, tc := range cases {
		if got := pdReason([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: pdReason(%q) = %q, want %q", tc.name, tc.body, got, tc.want)
		}
	}
}
