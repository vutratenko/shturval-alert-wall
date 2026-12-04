package httpapi

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/push"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type roleFixture struct {
	client.Reader
	revoked atomic.Bool
}

func (r *roleFixture) List(_ context.Context, out client.ObjectList, opts ...client.ListOption) error {
	list := out.(*unstructured.UnstructuredList)
	ns := (&client.ListOptions{}).ApplyOptions(opts).Namespace
	if ns == "backend" && list.GetKind() == "PermissionList" {
		list.Items = append(list.Items, fixture("read", ns, map[string]any{
			"scope_level": "namespaces",
			"granted_cluster_rules": []any{map[string]any{
				"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get", "list", "watch"},
			}},
		}))
	}
	if ns != "east" {
		return nil
	}
	for _, scope := range []string{"apps", "private"} {
		switch list.GetKind() {
		case "TenantList":
			list.Items = append(list.Items, fixture(scope, ns, map[string]any{
				"objects": map[string]any{"clusters": []any{"east"}, "namespaces": []any{scope}},
			}))
		case "GroupRoleList":
			if scope == "apps" && r.revoked.Load() {
				continue
			}
			list.Items = append(list.Items, fixture(scope, ns, map[string]any{
				"scope": scope, "claim": scope, "permissions": []any{"read"},
			}))
		}
	}
	return nil
}

func fixture(name, ns string, spec map[string]any) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec,
	}}
}

func TestScopedSnapshotStreamContextAndPush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader := &roleFixture{}
	policy := &authorization.Cache{Reader: reader, BackendNamespace: "backend", ScopeNamespaces: []string{"east"}}
	if err := policy.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	identity := func(id string) (string, []string, bool) { return id, []string{id}, true }
	hub := NewHub()
	now := time.Now()
	legacy := model.Alert{Fingerprint: "one", Alertname: "alpha", StartsAt: now, Labels: map[string]string{"cluster": "east", "namespace": "apps"}}
	hidden := model.Alert{Fingerprint: "two", Alertname: "bravo", StartsAt: now, Labels: map[string]string{"cluster": "east", "namespace": "private"}}
	previous := model.Snapshot{GeneratedAt: now}
	current := model.Snapshot{GeneratedAt: now.Add(time.Second), Clusters: []model.ClusterSummary{{Name: "collector", Reachable: true, Source: "collector", Alerts: []model.Alert{legacy, hidden}}}}
	hub.Update(current)
	start := func(user string) *Server {
		return &Server{Hub: hub, Policy: policy, Identity: func(string) (string, []string, bool) { return identity(user) }}
	}
	for _, tt := range []struct{ user, visible, other string }{{"apps", "alpha", "bravo"}, {"private", "bravo", "alpha"}} {
		rec := httptest.NewRecorder()
		start(tt.user).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot", nil))
		if body := rec.Body.String(); rec.Code != 200 || !strings.Contains(body, tt.visible) || strings.Contains(body, tt.other) {
			t.Fatalf("%s snapshot %d: %s", tt.user, rec.Code, body)
		}
	}
	app := start("apps")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/context?source=collector&fingerprint=two", nil))
	if rec.Code != 404 {
		t.Fatalf("hidden context: %d", rec.Code)
	}

	store, err := push.Open("")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"apps", "private"} {
		if err := store.SaveOwned(push.Subscription{Endpoint: user, Sub: user, SessionID: user, Keys: push.Keys{Auth: "auth", P256dh: "key"}}); err != nil {
			t.Fatal(err)
		}
	}
	payloads := map[string]string{}
	dispatch := push.Dispatcher{Store: store, Policy: policy, Identity: identity, Send: func(_ context.Context, sub push.Subscription, payload []byte) error {
		payloads[sub.Sub] = string(payload)
		return nil
	}}
	dispatch.NotifyScoped(ctx, previous, current)
	if !strings.Contains(payloads["apps"], "alpha") || strings.Contains(payloads["apps"], "bravo") ||
		!strings.Contains(payloads["private"], "bravo") || strings.Contains(payloads["private"], "alpha") {
		t.Fatalf("unexpected push: %v", payloads)
	}

	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/stream", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	stream := bufio.NewScanner(res.Body)
	if !stream.Scan() || stream.Text() != "event: snapshot" || !stream.Scan() ||
		!strings.Contains(stream.Text(), "alpha") || strings.Contains(stream.Text(), "bravo") {
		t.Fatalf("invalid initial SSE frame: %q, %v", stream.Text(), stream.Err())
	}
	reader.revoked.Store(true)
	if err := policy.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	for stream.Scan() {
		if stream.Text() == "event: access.reset" {
			if !stream.Scan() || stream.Text() != "data: 403" {
				t.Fatalf("unexpected reset: %q", stream.Text())
			}
			return
		}
	}
	t.Fatalf("stream did not reset after revoke: %v", stream.Err())
}
