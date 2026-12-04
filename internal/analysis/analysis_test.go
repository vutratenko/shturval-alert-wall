package analysis

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlannerRejectsUnboundEvidence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/analyze" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"summary":"diagnosis","findings":[{"evidenceId":"other","text":"finding"}]}`))
	}))
	defer server.Close()
	planner := Planner{URL: server.URL}
	_, err := planner.Analyze(context.Background(), []Evidence{{ID: "alert-1"}})
	if err == nil || !strings.Contains(err.Error(), "unknown evidence") {
		t.Fatalf("want unknown evidence error, got %v", err)
	}
}

func TestPlannerAcceptsBoundEvidence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"summary":"diagnosis","findings":[{"evidenceId":"alert-1","text":"finding"}],"limitations":[]}`))
	}))
	defer server.Close()
	report, err := (Planner{URL: server.URL}).Analyze(context.Background(), []Evidence{{ID: "alert-1"}})
	if err != nil || report.Summary != "diagnosis" {
		t.Fatalf("report = %+v, error = %v", report, err)
	}
}

func TestStoreClaimsFixOnceAndRecoversInterruptedApply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "analysis.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	record := Record{ID: "one", Owner: "operator", Status: "ready", CreatedAt: time.Now()}
	if err := store.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	record.Status = "applying"
	for _, want := range []bool{true, false} {
		changed, err := store.Transition(ctx, record, "ready")
		if err != nil || changed != want {
			t.Fatalf("claimed = %v, want %v, error = %v", changed, want, err)
		}
	}
	if _, err := store.Get(ctx, "one", "other"); err == nil {
		t.Fatal("another user read the submission")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.Get(ctx, "one", "operator")
	if err != nil || got.Status != "unconfirmed" {
		t.Fatalf("recovered %+v, error %v", got, err)
	}
}
