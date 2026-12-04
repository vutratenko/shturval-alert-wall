package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

func TestScopedAnalysisSelection(t *testing.T) {
	now := time.Now()
	makeAlert := func(fp, cluster, namespace string) model.Alert {
		return model.Alert{Fingerprint: fp, StartsAt: now, Labels: map[string]string{
			"cluster": cluster, "namespace": namespace,
		}}
	}
	snapshot := model.Snapshot{Clusters: []model.ClusterSummary{
		{Name: "first", Source: "am", Reachable: true, Alerts: []model.Alert{
			makeAlert("allowed", "first", "mine"), makeAlert("hidden", "first", "other"),
		}},
		{Name: "second", Source: "am", Reachable: true, Alerts: []model.Alert{makeAlert("other", "second", "mine")}},
	}}
	access := authorization.Access{Read: []authorization.Scope{{Cluster: "first", Namespace: "mine"}, {Cluster: "second"}}}
	allowed := analysis.Ref{Source: "am", Fingerprint: "allowed", StartsAt: now}
	if _, ok := scopedAlerts(snapshot, access, []analysis.Ref{allowed}); !ok {
		t.Fatal("expected selected alert")
	}
	for _, selection := range [][]analysis.Ref{
		{allowed, {Source: "am", Fingerprint: "hidden", StartsAt: now}},
		{allowed, {Source: "am", Fingerprint: "other", StartsAt: now}},
		{allowed, allowed},
		{{Source: "am", Fingerprint: "allowed", StartsAt: now.Add(-time.Hour)}},
	} {
		if _, ok := scopedAlerts(snapshot, access, selection); ok {
			t.Errorf("accepted invalid selection %+v", selection)
		}
	}
	record := analysis.Record{Scopes: []authorization.Scope{{Cluster: "first", Namespace: "mine"}, {Cluster: "first"}}}
	if canReadAnalysis(access, record) {
		t.Fatal("namespace-only access exposed cluster-level evidence")
	}
}

func TestDeploymentTargetRequiresOneTrustedTarget(t *testing.T) {
	fix := &analysis.ExecutorClient{Cluster: "pilot", Namespace: "apps"}
	alert := model.Alert{Labels: map[string]string{"cluster": "pilot", "namespace": "apps", "alert_wall_restart_deployment": "worker"}}
	unrelated := model.Alert{Labels: map[string]string{"cluster": "pilot", "namespace": "apps", "deployment": "worker"}}
	if target, ok := deploymentTarget(fix, []model.Alert{alert, alert}); !ok || target.Name != "worker" {
		t.Fatalf("target = %+v, ok = %v", target, ok)
	}
	if _, ok := deploymentTarget(fix, []model.Alert{alert, unrelated}); ok {
		t.Fatal("incident includes an alert without trusted attribution")
	}
}

func TestIncidentEvidenceUsesSafeTargetAndRuleContext(t *testing.T) {
	tests := []struct {
		alert model.Alert
		want  string
	}{
		{model.Alert{Alertname: "KubeHpaMaxedOut", Labels: map[string]string{
			"namespace": "apps", "horizontalpodautoscaler": "worker", "pod": "scraper",
		}}, "apps/worker"},
		{model.Alert{Alertname: "ChallengerProdTlsExpiringSoon", Description: "hidden annotation", Labels: map[string]string{
			"instance": "https://api.example.test/private?token=hidden",
		}}, "api.example.test"},
	}
	for _, tt := range tests {
		detail := incidentEvidence(tt.alert)
		if !strings.Contains(detail, tt.want) || strings.Contains(detail, "hidden") || strings.Contains(detail, "/private") || strings.Contains(detail, "scraper") {
			t.Errorf("%s unexpectedly returned %q", tt.alert.Alertname, detail)
		}
	}
}

func TestIncidentFallbackKeepsMetricsAndChecks(t *testing.T) {
	alerts := []model.Alert{{Alertname: "KubeHpaMaxedOut", Labels: map[string]string{
		"namespace": "apps", "horizontalpodautoscaler": "worker",
	}}}
	report := incidentFallback(alerts, []analysis.Evidence{
		{ID: "alert-1", Kind: "alert", Title: "KubeHpaMaxedOut"},
		{ID: "metric-1-1", Kind: "metric", Title: "Реплики HPA, лимит", Detail: "1"},
	})
	if report == nil || !strings.Contains(report.Summary, "apps/worker") || len(report.Findings) != 1 ||
		report.Findings[0].EvidenceID != "metric-1-1" || len(report.NextChecks) == 0 || report.RecommendRestart {
		t.Fatalf("unexpected fallback report: %+v", report)
	}
}

func TestApproveAnalysisChecksOriginHashAndCurrentAccess(t *testing.T) {
	ctx := context.Background()
	reader := &roleFixture{}
	policy := &authorization.Cache{Reader: reader, BackendNamespace: "backend", ScopeNamespaces: []string{"east"}}
	if err := policy.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := analysis.Open(filepath.Join(t.TempDir(), "analysis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var calls atomic.Int32
	executor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apply" {
			t.Errorf("unexpected call %s", r.URL.Path)
		}
		calls.Add(1)
		_, _ = w.Write([]byte(`{"status":"verifying"}`))
	}))
	defer executor.Close()
	now := time.Now()
	plan := &analysis.Plan{
		Target: analysis.Target{Cluster: "east", Namespace: "apps", Name: "worker"},
		UID:    "old", ResourceVersion: "1", ExpiresAt: now.Add(time.Minute),
	}
	record := analysis.Record{ID: "one", Owner: "operator", Status: "ready", CreatedAt: now, Plan: plan,
		Scopes: []authorization.Scope{{Cluster: "east", Namespace: "apps"}},
		Refs:   []analysis.Ref{{Source: "collector", Fingerprint: "one", StartsAt: now}},
	}
	if err := store.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	analyses := NewAnalyses(ctx, store, analysis.Planner{})
	analyses.Fix = &analysis.ExecutorClient{URL: executor.URL, Token: "service", Cluster: "east", Namespace: "apps"}
	analyses.Users = map[string]string{"operator": "kube-operator"}
	analyses.Origin = "https://wall.test"
	hub := NewHub()
	hub.Update(model.Snapshot{GeneratedAt: now, Clusters: []model.ClusterSummary{{
		Source: "collector", Reachable: true, Alerts: []model.Alert{{
			Fingerprint: "one", StartsAt: now, Labels: map[string]string{
				"cluster": "east", "namespace": "apps", "alert_wall_restart_deployment": "worker",
			},
		}},
	}}})
	server := (&Server{Hub: hub, Policy: policy, Analyses: analyses,
		Identity: func(_ string) (string, []string, bool) { return "operator", []string{"apps"}, true }}).Handler()
	approve := func(origin, hash string, want int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/analyses/one/approve",
			strings.NewReader(fmt.Sprintf(`{"planHash":%q}`, hash)))
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, request)
		if rec.Code != want {
			t.Fatalf("approve = %d, want %d: %s", rec.Code, want, rec.Body.String())
		}
	}
	hash := plan.Hash(record.ID)
	approve("https://untrusted.test", hash, 403)
	approve(analyses.Origin, "changed", 404)
	reader.revoked.Store(true)
	approve(analyses.Origin, hash, 403)
	reader.revoked.Store(false)
	if err := policy.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	approve(analyses.Origin, hash, 202)
	approve(analyses.Origin, hash, 202)
	if got := calls.Load(); got != 1 {
		t.Errorf("executor called %d times, want one", got)
	}
}
