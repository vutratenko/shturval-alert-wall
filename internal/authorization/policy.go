// Package authorization reads Shturval access assignments and evaluates alert scopes.
package authorization

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ErrUnavailable = errors.New("Shturval authorization policy unavailable")

type Scope struct {
	Cluster, Namespace string
}

type Access struct {
	Read, Silence []Scope
}

func match(scopes []Scope, cluster, namespace string) bool {
	for _, s := range scopes {
		if s.Cluster == "" || (cluster != "" && cluster != "unknown" && s.Cluster == cluster &&
			(s.Namespace == "" || s.Namespace == namespace)) {
			return true
		}
	}
	return false
}

func (a Access) CanRead(alert model.Alert) bool {
	return match(a.Read, alert.Labels["cluster"], alert.Labels["namespace"])
}

func (a Access) CanSilence(alert model.Alert) bool {
	cluster := alert.Labels["cluster"]
	return cluster != "" && cluster != "unknown" && a.CanRead(alert) &&
		match(a.Silence, cluster, alert.Labels["namespace"])
}

func (a Access) CanReadCluster(cluster string) bool { return match(a.Read, cluster, "") }

// CanExpire checks the scope enforced by Alertmanager itself, including future matches.
func (a Access) CanExpire(matchers []model.Matcher) bool {
	labels := map[string]string{}
	for _, m := range matchers {
		if m.IsEqual && !m.IsRegex && m.Value != "" && (m.Name == "cluster" || m.Name == "namespace") {
			if old := labels[m.Name]; old != "" && old != m.Value {
				return false
			}
			labels[m.Name] = m.Value
		}
	}
	return a.CanSilence(model.Alert{Labels: labels})
}

type grant struct {
	scope         Scope
	read, silence bool
}

type index struct {
	users, groups map[string][]grant
	loaded        time.Time
}

type Cache struct {
	Reader           client.Reader
	BackendNamespace string
	// ScopeNamespaces are trusted management namespaces for cluster/namespace grants.
	ScopeNamespaces []string
	mu              sync.RWMutex
	refreshMu       sync.Mutex
	index           index
}

func (c *Cache) Resolve(subject string, groups []string) (Access, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if time.Since(c.index.loaded) >= time.Minute {
		return Access{}, ErrUnavailable
	}
	var a Access
	add := func(grants []grant) {
		for _, g := range grants {
			if g.read {
				a.Read = append(a.Read, g.scope)
			}
			if g.silence {
				a.Silence = append(a.Silence, g.scope)
			}
		}
	}
	add(c.index.users[subject])
	for _, group := range groups {
		add(c.index.groups[group])
	}
	a.Read = canonical(a.Read)
	a.Silence = canonical(a.Silence)
	return a, nil
}

func canonical(scopes []Scope) []Scope {
	slices.SortFunc(scopes, func(a, b Scope) int {
		if a.Cluster != b.Cluster {
			return strings.Compare(a.Cluster, b.Cluster)
		}
		return strings.Compare(a.Namespace, b.Namespace)
	})
	return slices.Compact(scopes)
}

func (c *Cache) list(ctx context.Context, kind, namespace string) ([]unstructured.Unstructured, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "permissions.shturval.tech", Version: "v1beta1", Kind: kind + "List"})
	err := c.Reader.List(ctx, &list, client.InNamespace(namespace))
	return list.Items, err
}

func (c *Cache) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	started := time.Now()
	permissions, err := c.list(ctx, "Permission", c.BackendNamespace)
	if err != nil {
		return err
	}
	catalog := liveObjects(permissions)
	next := index{users: map[string][]grant{}, groups: map[string][]grant{}, loaded: started}
	for _, namespace := range slices.Compact(sortedNamespaces(c.BackendNamespace, c.ScopeNamespaces)) {
		tenants, err := c.list(ctx, "Tenant", namespace)
		if err != nil {
			return err
		}
		scopes := liveObjects(tenants)
		legacy, err := c.list(ctx, "Scope", namespace)
		if err != nil {
			return err
		}
		for _, scope := range liveObjects(legacy) {
			// A generated Scope can outlive a removed Tenant during reconciliation.
			if slices.ContainsFunc(scope.GetOwnerReferences(), func(ref metav1.OwnerReference) bool { return ref.Kind == "Tenant" }) {
				continue
			}
			if _, exists := scopes[scope.GetName()]; !exists {
				scopes[scope.GetName()] = scope
			}
		}
		for _, tenant := range tenants {
			if tenant.GetDeletionTimestamp() != nil {
				delete(scopes, tenant.GetName())
			}
		}
		for _, kind := range []string{"UserRole", "GroupRole"} {
			roles, err := c.list(ctx, kind, namespace)
			if err != nil {
				return err
			}
			target, field := next.users, "username"
			if kind == "GroupRole" {
				target, field = next.groups, "claim"
			}
			for _, role := range roles {
				if role.GetDeletionTimestamp() != nil {
					continue
				}
				subject := specString(role, field)
				if subject == "" {
					continue
				}
				tenant, exists := scopes[specString(role, "scope")]
				if !exists {
					continue
				}
				scopes, level := tenantScopes(tenant, c.BackendNamespace)
				if level == "" {
					continue
				}
				names, _, _ := unstructured.NestedStringSlice(role.Object, "spec", "permissions")
				for _, name := range names {
					permission, ok := catalog[name]
					if !ok || specString(permission, "scope_level") != level {
						continue
					}
					actions, _, _ := unstructured.NestedStringSlice(permission.Object, "spec", "granted_platform_permissions")
					read, silence := allowsListingPods(permission), slices.Contains(actions, "alerts-silence")
					if !read && !silence {
						continue
					}
					for _, scope := range scopes {
						target[subject] = append(target[subject], grant{scope: scope, read: read, silence: silence})
					}
				}
			}
		}
	}
	c.mu.Lock()
	c.index = next
	c.mu.Unlock()
	return nil
}

func sortedNamespaces(backend string, scopes []string) []string {
	out := append([]string{backend}, scopes...)
	slices.Sort(out)
	return out
}

func liveObjects(objects []unstructured.Unstructured) map[string]unstructured.Unstructured {
	out := make(map[string]unstructured.Unstructured)
	for _, obj := range objects {
		if obj.GetDeletionTimestamp() == nil {
			out[obj.GetName()] = obj
		}
	}
	return out
}

func specString(o unstructured.Unstructured, key string) string {
	value, _, _ := unstructured.NestedString(o.Object, "spec", key)
	return value
}

// Use a single unrestricted Kubernetes resource rule to establish namespace-wide read access.
func allowsListingPods(permission unstructured.Unstructured) bool {
	rules, _, err := unstructured.NestedSlice(permission.Object, "spec", "granted_cluster_rules")
	if err != nil {
		return false
	}
	matches := func(rule map[string]any, field, want string) bool {
		values, _, err := unstructured.NestedStringSlice(rule, field)
		return err == nil && (slices.Contains(values, want) || slices.Contains(values, "*"))
	}
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		names, _, namesErr := unstructured.NestedStringSlice(rule, "resourceNames")
		urls, _, urlsErr := unstructured.NestedStringSlice(rule, "nonResourceURLs")
		if namesErr != nil || len(names) != 0 || urlsErr != nil || len(urls) != 0 {
			continue
		}
		if matches(rule, "apiGroups", "") && matches(rule, "resources", "pods") && matches(rule, "verbs", "list") {
			return true
		}
	}
	return false
}

func tenantScopes(o unstructured.Unstructured, backend string) ([]Scope, string) {
	objects, _, err := unstructured.NestedMap(o.Object, "spec", "objects")
	if err != nil {
		return nil, ""
	}
	values := func(key string) []string {
		s, _, _ := unstructured.NestedStringSlice(objects, key)
		return s
	}
	c, n, p := values("clusters"), values("namespaces"), values("platform")
	if o.GetNamespace() == backend && o.GetName() == "platform" &&
		slices.Equal(p, []string{"*"}) && slices.Equal(c, []string{"*"}) &&
		(len(objects) == 2 || (len(objects) == 3 && slices.Equal(n, []string{"*"}))) {
		return []Scope{{}}, "platform"
	}
	if len(c) != 1 || c[0] == "" || c[0] == "*" || c[0] == "unknown" || o.GetNamespace() != c[0] {
		return nil, ""
	}
	if len(objects) == 1 {
		return []Scope{{Cluster: c[0]}}, "clusters"
	}
	if len(objects) != 2 || len(n) == 0 || slices.Contains(n, "") || slices.Contains(n, "*") {
		return nil, ""
	}
	scopes := make([]Scope, 0, len(n))
	for _, namespace := range n {
		scopes = append(scopes, Scope{Cluster: c[0], Namespace: namespace})
	}
	return scopes, "namespaces"
}
