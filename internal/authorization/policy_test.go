package authorization

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/mood"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestNamespaceGrant(t *testing.T) {
	grants := Access{Read: []Scope{{Cluster: "east", Namespace: "apps"}}}
	for _, tt := range []struct {
		cluster, namespace string
		want               bool
	}{
		{"east", "apps", true}, {"west", "apps", false},
		{"east", "", false}, {"", "apps", false},
	} {
		a := model.Alert{Cluster: "east", Labels: map[string]string{"cluster": tt.cluster, "namespace": tt.namespace}}
		if got := grants.CanRead(a); got != tt.want {
			t.Errorf("%+v: %v", tt, got)
		}
		if grants.CanSilence(a) {
			t.Error("read grant allowed silence")
		}
	}
}

func object(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "permissions.shturval.tech/v1beta1", "kind": kind,
		"metadata": map[string]any{"namespace": namespace, "name": name}, "spec": spec,
	}}
}

func podRule(groups, resources, verbs []any, names any) map[string]any {
	rule := map[string]any{"apiGroups": groups, "resources": resources, "verbs": verbs}
	if names != nil {
		rule["resourceNames"] = names
	}
	return rule
}

func TestPermissionAllowsListingPods(t *testing.T) {
	core, pods, list, all := []any{""}, []any{"pods"}, []any{"list"}, []any{"*"}
	for _, tt := range []struct {
		name  string
		rules []any
		want  bool
	}{
		{"ordinary pod reader", []any{podRule(core, pods, list, nil)}, true},
		{"wildcards", []any{podRule(all, all, all, []any{})}, true},
		{"wrong group", []any{podRule([]any{"apps"}, pods, list, nil)}, false},
		{"named pods only", []any{podRule(core, pods, list, []any{"db-0"})}, false},
		{"invalid names", []any{podRule(core, pods, list, "db-0")}, false},
		{"get and watch only", []any{podRule(core, pods, []any{"get", "watch"}, nil)}, false},
		{"pod subresources", []any{podRule(core, []any{"pods/log", "pods/*"}, list, nil)}, false},
		{"non-resource URLs", []any{map[string]any{"nonResourceURLs": all, "verbs": all}}, false},
		{"conditions split across rules", []any{podRule(core, pods, []any{"get"}, nil), podRule(core, []any{"services"}, list, nil)}, false},
		{"legacy alert marker without pod access", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			permission := object("Permission", "backend", "read", map[string]any{
				"granted_platform_permissions": []any{"alerts-get"},
				"granted_cluster_rules":        tt.rules,
			})
			if got := allowsListingPods(*permission); got != tt.want {
				t.Fatalf("allowsListingPods = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCacheAssignmentsAndRevocation(t *testing.T) {
	ctx := context.Background()
	permission := object("Permission", "backend", "read", map[string]any{
		"scope_level":           "namespaces",
		"granted_cluster_rules": []any{podRule([]any{""}, []any{"pods"}, []any{"list"}, nil)},
	})
	tenant := object("Tenant", "east", "arbitrary-scope-name", map[string]any{
		"objects": map[string]any{"clusters": []any{"east"}, "namespaces": []any{"apps", "tools"}},
	})
	group := object("GroupRole", "east", "dev-group", map[string]any{
		"scope": tenant.GetName(), "claim": "dev", "permissions": []any{"read"},
	})
	user := object("UserRole", "east", "alice-role", map[string]any{
		"scope": tenant.GetName(), "username": "alice", "permissions": []any{"read"},
	})
	reader := &policyReader{objects: []*unstructured.Unstructured{permission, tenant, group, user}}
	cache := &Cache{Reader: reader, BackendNamespace: "backend", ScopeNamespaces: []string{"east"}}
	if _, err := cache.Resolve("alice", nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("uninitialized cache: %v", err)
	}
	if err := cache.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	east := model.Alert{Labels: map[string]string{"cluster": "east", "namespace": "apps"}}
	tools := model.Alert{Labels: map[string]string{"cluster": "east", "namespace": "tools"}}
	west := model.Alert{Labels: map[string]string{"cluster": "west", "namespace": "apps"}}
	for _, tt := range []struct {
		user   string
		groups []string
		want   bool
	}{
		{"alice", nil, true}, {"bob", []string{"dev"}, true}, {"bob", []string{"Dev"}, false},
	} {
		a, err := cache.Resolve(tt.user, tt.groups)
		if err != nil || a.CanRead(east) != tt.want || a.CanRead(tools) != tt.want || a.CanRead(west) || a.CanSilence(east) ||
			a.CanRead(model.Alert{Labels: map[string]string{"cluster": "east", "namespace": "private"}}) {
			t.Fatalf("%+v: %+v, %v", tt, a, err)
		}
	}
	reader.objects = []*unstructured.Unstructured{permission, tenant, user}
	if err := cache.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := cache.Resolve("bob", []string{"dev"}); a.CanRead(east) {
		t.Fatal("deleted grant still active")
	}
	cache.Reader = failedReader{Reader: reader}
	if err := cache.Refresh(ctx); err == nil {
		t.Fatal("expected refresh failure")
	}
	if a, _ := cache.Resolve("alice", nil); !a.CanRead(east) {
		t.Fatal("successful index discarded")
	}
	cache.index.loaded = time.Now().Add(-time.Minute)
	if _, err := cache.Resolve("alice", nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale cache: %v", err)
	}
}

type failedReader struct{ client.Reader }

type policyReader struct {
	client.Reader
	objects []*unstructured.Unstructured
}

func (r *policyReader) List(_ context.Context, out client.ObjectList, opts ...client.ListOption) error {
	list := out.(*unstructured.UnstructuredList)
	options := (&client.ListOptions{}).ApplyOptions(opts)
	for _, obj := range r.objects {
		if obj.GetKind()+"List" == list.GetKind() && obj.GetNamespace() == options.Namespace {
			list.Items = append(list.Items, *obj.DeepCopy())
		}
	}
	return nil
}

func (failedReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("list failed")
}

func TestProjectionRebuildsEpisodesWithoutHiddenRoot(t *testing.T) {
	now := time.Now()
	makeAlert := func(ns string, sev model.Bucket) model.Alert {
		return model.Alert{Fingerprint: ns, Alertname: ns, Severity: sev, StartsAt: now,
			Labels: map[string]string{"cluster": "east", "namespace": ns, "node": "shared"}}
	}
	public := makeAlert("apps", model.BucketWarning)
	secret := makeAlert("private", model.BucketCritical)
	raw := model.Snapshot{GeneratedAt: now, Clusters: []model.ClusterSummary{{Name: "collector", Source: "collector", Reachable: true, Alerts: []model.Alert{secret, public}}}}
	p := Projector{Thresholds: mood.DefaultThresholds(), GroupWindow: time.Minute}
	got := p.Snapshot(raw, Access{Read: []Scope{{Cluster: "east", Namespace: "apps"}}})
	if len(got.Clusters) != 1 || got.Clusters[0].Counts != (model.Counts{Warning: 1}) {
		t.Fatalf("unexpected projection: %+v", got)
	}
	g := got.Clusters[0].Groups[0]
	if g.Root.Fingerprint != "apps" || len(g.Members) != 1 || g.Severity != model.BucketWarning {
		t.Fatalf("unexpected group: %+v", g)
	}
}

func TestSilenceMustBeBoundToAuthorizedScope(t *testing.T) {
	a := Access{Read: []Scope{{Cluster: "east", Namespace: "apps"}}, Silence: []Scope{{Cluster: "east", Namespace: "apps"}}}
	cluster := model.Matcher{Name: "cluster", Value: "east", IsEqual: true}
	namespace := model.Matcher{Name: "namespace", Value: "apps", IsEqual: true}
	if a.CanExpire([]model.Matcher{cluster}) || a.CanExpire([]model.Matcher{namespace}) {
		t.Fatal("allowed a broad silence")
	}
	if !a.CanExpire([]model.Matcher{cluster, namespace}) {
		t.Fatal("denied a scoped silence")
	}
	namespace.IsRegex = true
	if a.CanExpire([]model.Matcher{cluster, namespace}) {
		t.Fatal("accepted a regex as scope proof")
	}
}
