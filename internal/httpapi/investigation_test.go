package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

func TestInvestigationRetainsCheckedEvidenceOnRateLimit(t *testing.T) {
	ctx := context.Background()
	policy := &authorization.Cache{Reader: &roleFixture{}, BackendNamespace: "backend", ScopeNamespaces: []string{"east"}}
	if err := policy.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := analysis.Open(filepath.Join(t.TempDir(), "analysis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var calls atomic.Int32
	planner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/step" {
			t.Errorf("unexpected planner path %s", r.URL.Path)
		}
		var input analysis.StepRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"id":"call-1","tool":{"name":"get_resource","kind":"HPA","resource":"worker"}}`))
			return
		}
		if len(input.History) != 1 || input.History[0].ID != "call-1" {
			t.Errorf("missing tool evidence: %+v", input.History)
		}
		_, _ = w.Write([]byte(`{"reason":"rate_limited"}`))
	}))
	defer planner.Close()
	var readerDenied atomic.Bool
	reader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input analysis.ReadRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if input.Namespace != "apps" || input.Identity.User != "shturval:operator" {
			t.Errorf("wrong execution scope: %+v", input)
		}
		if r.URL.Path == "/authorize" {
			if len(input.Checks) != 1 || input.Checks[0].Name != "worker" {
				t.Errorf("wrong audit checks: %+v", input.Checks)
			}
			if readerDenied.Load() {
				w.WriteHeader(403)
			} else {
				w.WriteHeader(204)
			}
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"readyReplicas":1}],"checks":[{"kind":"HPA","verb":"get","name":"worker"}]}`))
	}))
	defer reader.Close()
	analyses := NewAnalyses(ctx, store, analysis.Planner{URL: planner.URL, Token: "model"})
	analyses.InvestigationEnabled = true
	analyses.Reader = &analysis.ReaderClient{URL: reader.URL, Token: "reader"}
	analyses.ReaderCluster = "east"
	analyses.ResolveInvestigationIdentity = func(_ context.Context, issuer, subject string, claims []string) (analysis.Identity, error) {
		if issuer != "https://issuer.example" || subject != "operator" || len(claims) != 1 || claims[0] != "apps" {
			t.Errorf("unexpected OIDC session: %q, %q, %v", issuer, subject, claims)
		}
		return analysis.Identity{User: "shturval:" + subject, Groups: []string{"shturval:" + claims[0]}}, nil
	}
	server := &Server{Policy: policy, Analyses: analyses,
		Identity: func(_ string) (string, []string, bool) { return "operator", []string{"apps"}, true },
		OIDCIdentity: func(session string) (string, string, []string, bool) {
			return "https://issuer.example", "operator", []string{"apps"}, session == "session"
		}}
	record := analysis.Record{ID: "one", Owner: "operator", CreatedAt: time.Now(), Status: "analyzing",
		Scopes: []authorization.Scope{{Cluster: "east", Namespace: "apps"}}}
	if err := store.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	pilot := model.Alert{Alertname: "KubeHpaMaxedOut", Labels: map[string]string{
		"cluster": "east", "namespace": "apps", "horizontalpodautoscaler": "worker",
	}}
	other := model.Alert{Labels: map[string]string{"cluster": "east", "namespace": "other"}}
	if legacy := server.investigateSelected(&record, []model.Alert{pilot, other}, "session"); len(legacy) != 1 || legacy[0].Labels["namespace"] != "other" {
		t.Fatalf("unexpected monitoring-only alerts: %+v", legacy)
	}
	stored, err := store.Get(ctx, record.ID, record.Owner)
	if err != nil || len(stored.Investigations) != 1 {
		t.Fatalf("missing stored investigation: %+v, %v", stored, err)
	}
	run := stored.Investigations[0]
	if run.Status != "partial" || run.Reason != "rate_limited" || len(run.Evidence) != 2 || run.Evidence[1].ID != "step-1" {
		t.Fatalf("unexpected partial run: %+v", run)
	}
	readerDenied.Store(true)
	if server.canReadInvestigations(ctx, stored, "session") {
		t.Fatal("revoked operator received saved resource evidence")
	}
	readerDenied.Store(false)
	if server.canReadInvestigations(ctx, stored, "expired") {
		t.Fatal("expired session received saved resource evidence")
	}
}

func TestInvestigationSelectionSeparatesNamespaces(t *testing.T) {
	ctx := context.Background()
	store, err := analysis.Open(filepath.Join(t.TempDir(), "analysis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	analyses := NewAnalyses(ctx, store, analysis.Planner{})
	analyses.Reader = &analysis.ReaderClient{}
	analyses.ReaderCluster = "east"
	server := &Server{Analyses: analyses}
	record := analysis.Record{ID: "stack", Owner: "operator", CreatedAt: time.Now(), Status: "analyzing",
		Scopes: []authorization.Scope{{Cluster: "east", Namespace: "apps"}, {Cluster: "east", Namespace: "jobs"}}}
	if err := store.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	alert := func(cluster, namespace, name string) model.Alert {
		return model.Alert{Alertname: name, Labels: map[string]string{"cluster": cluster, "namespace": namespace}}
	}
	legacy := server.investigateSelected(&record, []model.Alert{
		alert("east", "apps", "AppAlert"), alert("east", "jobs", "JobAlert"), alert("east", "apps", "SecondAppAlert"),
		alert("east", "unverified", "UnverifiedAlert"), alert("east", "", "GlobalAlert"), alert("west", "apps", "RemoteAlert"),
	}, "session")
	if len(legacy) != 3 || len(record.Investigations) != 2 {
		t.Fatalf("unexpected partition: %d legacy, %+v", len(legacy), record.Investigations)
	}
	apps, jobs := record.Investigations[0], record.Investigations[1]
	if apps.Cluster != "east" || apps.Namespace != "apps" || len(apps.Evidence) != 2 ||
		apps.Evidence[0].Title != "AppAlert" || apps.Evidence[1].Title != "SecondAppAlert" ||
		jobs.Cluster != "east" || jobs.Namespace != "jobs" || len(jobs.Evidence) != 1 || jobs.Evidence[0].Title != "JobAlert" {
		t.Fatalf("namespaces mixed: %+v", record.Investigations)
	}
}
