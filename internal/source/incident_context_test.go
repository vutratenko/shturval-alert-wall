package source

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

func TestHPAContextUsesHPAInsteadOfScraperPod(t *testing.T) {
	alert := model.Alert{Alertname: "KubeHpaMaxedOut", Labels: map[string]string{
		"cluster": "east", "namespace": "apps", "horizontalpodautoscaler": "worker", "pod": "kube-state-metrics",
	}}
	queries := ContextQueries(alert)
	if len(queries) != 3 {
		t.Fatalf("want current, desired and max replicas, got %+v", queries)
	}
	for _, q := range queries {
		if !strings.Contains(q.Query, `cluster="east"`) || !strings.Contains(q.Query, `namespace="apps"`) ||
			!strings.Contains(q.Query, `horizontalpodautoscaler="worker"`) || strings.Contains(q.Query, "pod=") {
			t.Errorf("query is not bound to the HPA: %q", q.Query)
		}
	}
}

func TestTLSContextChecksScopeAndReturnsExpiry(t *testing.T) {
	now := time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
	alert := model.Alert{Alertname: "ChallengerProdTlsExpiringSoon", StartsAt: now.Add(-24 * time.Hour), Labels: map[string]string{
		"cluster": "east", "namespace": "apps", "job": "challenger-prod-endpoints",
		"instance": "https://api.example.test/health?token=hidden",
	}}
	if target := IncidentTarget(alert); target != "api.example.test" {
		t.Fatalf("target = %q", target)
	}
	calls := 0
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		query := r.URL.Query()
		if query.Get("start") != fmt.Sprint(now.Add(-15*time.Minute).Unix()) ||
			!strings.Contains(query.Get("query"), `cluster="east"`) ||
			!strings.Contains(query.Get("query"), `job="challenger-prod-endpoints"`) {
			t.Errorf("unexpected query %v", query)
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"result":[{"values":[[0,"%d"]]}]}}`, now.Add(48*time.Hour).Unix())
	}))
	defer vm.Close()
	closed, err := QueryScopedContext(context.Background(), vm.URL, vm.Client(), alert, now, false)
	if err != nil || len(closed.Samples) != 0 || calls != 0 {
		t.Fatalf("namespace-only request reached cluster metrics: %+v, %v", closed, err)
	}
	got, err := QueryScopedContext(context.Background(), vm.URL, vm.Client(), alert, now, true)
	if err != nil || len(got.Samples) != 1 || got.Samples[0].After != "2026-12-06T17:00:00Z" {
		t.Fatalf("expiry context = %+v, %v", got, err)
	}
}
