package analysis

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	authclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

var ErrReadDenied = errors.New("investigation read denied")

type Tool struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Resource string `json:"resource"`
}

type PermissionCheck struct {
	Kind string `json:"kind"`
	Verb string `json:"verb"`
	Name string `json:"name,omitempty"`
}

type ReadRequest struct {
	Namespace string            `json:"namespace"`
	Identity  Identity          `json:"identity"`
	Tool      Tool              `json:"tool"`
	Checks    []PermissionCheck `json:"checks,omitempty"`
}

type ReadResult struct {
	Items  []map[string]any  `json:"items"`
	Checks []PermissionCheck `json:"checks"`
}

type ReaderClient struct{ URL, Token string }

func (c ReaderClient) Read(ctx context.Context, req ReadRequest) (ReadResult, error) {
	var out ReadResult
	err := postInternal(ctx, c.URL+"/read", c.Token, req, &out, 8*time.Second)
	return out, err
}

func (c ReaderClient) Authorize(ctx context.Context, req ReadRequest) error {
	return postInternal(ctx, c.URL+"/authorize", c.Token, req, nil, 8*time.Second)
}

var resourceKinds = map[string]schema.GroupVersionResource{
	"Pod":         {Version: "v1", Resource: "pods"},
	"Event":       {Version: "v1", Resource: "events"},
	"ReplicaSet":  {Group: "apps", Version: "v1", Resource: "replicasets"},
	"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"HPA":         {Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"},
	"Job":         {Group: "batch", Version: "v1", Resource: "jobs"},
}

type Reader struct {
	Kube  dynamic.Interface
	Auth  authclient.AuthorizationV1Interface
	Token string
}

func (r Reader) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, path := range []string{"/read", "/authorize"} {
		m.HandleFunc("POST "+path, r.serve)
	}
	return m
}

func (r Reader) serve(w http.ResponseWriter, req *http.Request) {
	if r.Token == "" || subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+r.Token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body ReadRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF ||
		!ValidInvestigationNamespace(body.Namespace) || !strings.HasPrefix(body.Identity.User, identityPrefix) ||
		!validIdentityPart(strings.TrimPrefix(body.Identity.User, identityPrefix)) || len(body.Identity.Groups) > 40 ||
		slices.ContainsFunc(body.Identity.Groups, func(group string) bool {
			return group != "system:authenticated" && (!strings.HasPrefix(group, identityPrefix) ||
				!validIdentityPart(strings.TrimPrefix(group, identityPrefix)))
		}) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 6*time.Second)
	defer cancel()
	if req.URL.Path == "/authorize" {
		if len(body.Checks) > 40 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, check := range body.Checks {
			if !r.allowed(ctx, body.Namespace, body.Identity, check) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	result, err := r.read(ctx, body)
	if errors.Is(err, ErrReadDenied) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func ValidInvestigationNamespace(namespace string) bool {
	return namespace != "" && len(validation.IsDNS1123Label(namespace)) == 0
}

func (r Reader) allowed(ctx context.Context, namespace string, identity Identity, check PermissionCheck) bool {
	resource, ok := resourceKinds[check.Kind]
	if !ok || (check.Verb != "get" && check.Verb != "list") || r.Auth == nil {
		return false
	}
	if (check.Verb == "get" && (check.Name == "" || len(validation.IsDNS1123Subdomain(check.Name)) != 0)) ||
		(check.Verb == "list" && check.Name != "") {
		return false
	}
	response, err := r.Auth.LocalSubjectAccessReviews(namespace).Create(ctx, &authv1.LocalSubjectAccessReview{
		Spec: authv1.SubjectAccessReviewSpec{
			User: identity.User, Groups: identity.Groups,
			ResourceAttributes: &authv1.ResourceAttributes{Namespace: namespace, Group: resource.Group,
				Version: resource.Version, Resource: resource.Resource, Verb: check.Verb, Name: check.Name},
		},
	}, metav1.CreateOptions{})
	return err == nil && response.Status.Allowed && !response.Status.Denied && response.Status.EvaluationError == ""
}

func (r Reader) read(ctx context.Context, req ReadRequest) (ReadResult, error) {
	out := ReadResult{Items: []map[string]any{}}
	tool := req.Tool
	if tool.Kind == "Event" || (tool.Name != "get_resource" && tool.Name != "list_related" && tool.Name != "list_events") {
		return out, ErrReadDenied
	}
	permit := func(check PermissionCheck) bool {
		if !r.allowed(ctx, req.Namespace, req.Identity, check) {
			return false
		}
		out.Checks = append(out.Checks, check)
		return true
	}
	load := func(kind, name string) (*unstructured.Unstructured, error) {
		if kind == "Event" || !permit(PermissionCheck{Kind: kind, Name: name, Verb: "get"}) {
			return nil, ErrReadDenied
		}
		return r.Kube.Resource(resourceKinds[kind]).Namespace(req.Namespace).Get(ctx, name, metav1.GetOptions{})
	}
	object, err := load(tool.Kind, tool.Resource)
	if err != nil {
		return out, err
	}
	switch tool.Name {
	case "get_resource":
		out.Items = append(out.Items, projectResource(tool.Kind, object))
	case "list_events":
		if object.GetUID() == "" || !permit(PermissionCheck{Kind: "Event", Verb: "list"}) {
			return out, ErrReadDenied
		}
		list, err := r.Kube.Resource(resourceKinds["Event"]).Namespace(req.Namespace).List(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(object.GetUID())).String(), Limit: 12,
		})
		if err != nil {
			return out, err
		}
		for _, event := range list.Items {
			out.Items = append(out.Items, projectEvent(&event))
		}
	case "list_related":
		if err := r.related(ctx, req.Namespace, tool.Kind, object, load, permit, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (r Reader) related(ctx context.Context, namespace, kind string, object *unstructured.Unstructured,
	load func(string, string) (*unstructured.Unstructured, error), permit func(PermissionCheck) bool, out *ReadResult) error {
	for _, owner := range object.GetOwnerReferences() {
		if owner.Controller == nil || !*owner.Controller {
			continue
		}
		if item, err := load(owner.Kind, owner.Name); err == nil && item.GetUID() == owner.UID {
			out.Items = append(out.Items, projectResource(owner.Kind, item))
		}
		break
	}
	if kind == "HPA" {
		target, _, _ := unstructured.NestedString(object.Object, "spec", "scaleTargetRef", "kind")
		name, _, _ := unstructured.NestedString(object.Object, "spec", "scaleTargetRef", "name")
		if target == "Deployment" || target == "StatefulSet" {
			item, err := load(target, name)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, projectResource(target, item))
		}
		return nil
	}
	child := map[string]string{"Deployment": "ReplicaSet", "ReplicaSet": "Pod", "StatefulSet": "Pod", "Job": "Pod"}[kind]
	if child == "" || object.GetUID() == "" {
		return nil
	}
	selectorMap, _, err := unstructured.NestedMap(object.Object, "spec", "selector")
	if err != nil || len(selectorMap) == 0 {
		return nil
	}
	raw, _ := json.Marshal(selectorMap)
	var labelSelector metav1.LabelSelector
	if err := json.Unmarshal(raw, &labelSelector); err != nil {
		return err
	}
	sel, err := metav1.LabelSelectorAsSelector(&labelSelector)
	if err != nil || sel.Empty() {
		return err
	}
	if !permit(PermissionCheck{Kind: child, Verb: "list"}) {
		return ErrReadDenied
	}
	list, err := r.Kube.Resource(resourceKinds[child]).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: sel.String(), Limit: 12,
	})
	if err != nil {
		return err
	}
	for _, item := range list.Items {
		if slices.ContainsFunc(item.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
			return ref.Controller != nil && *ref.Controller && ref.UID == object.GetUID()
		}) {
			out.Items = append(out.Items, projectResource(child, &item))
		}
	}
	return nil
}

var safeReason = regexp.MustCompile(`^[A-Za-z0-9_-]{1,60}$`)

func projectResource(kind string, obj *unstructured.Unstructured) map[string]any {
	out := map[string]any{"kind": kind, "name": obj.GetName()}
	for _, key := range []string{"replicas", "currentReplicas", "desiredReplicas", "readyReplicas", "availableReplicas", "updatedReplicas", "active", "succeeded", "failed"} {
		if value, ok, _ := unstructured.NestedInt64(obj.Object, "status", key); ok {
			out[key] = value
		}
	}
	if phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase"); safeReason.MatchString(phase) {
		out["phase"] = phase
	}
	if kind == "HPA" {
		for _, key := range []string{"minReplicas", "maxReplicas"} {
			if value, ok, _ := unstructured.NestedInt64(obj.Object, "spec", key); ok {
				out[key] = value
			}
		}
	}
	if values, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions"); len(values) != 0 {
		conditions := make([]map[string]string, 0, min(len(values), 8))
		for _, value := range values[:min(len(values), 8)] {
			if item, ok := value.(map[string]any); ok {
				result := map[string]string{}
				for _, field := range []string{"type", "status", "reason"} {
					if v, ok := item[field].(string); ok && safeReason.MatchString(v) {
						result[field] = v
					}
				}
				conditions = append(conditions, result)
			}
		}
		out["conditions"] = conditions
	}
	if kind == "Pod" {
		if values, _, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses"); len(values) != 0 {
			result := make([]map[string]any, 0, min(len(values), 8))
			for _, value := range values[:min(len(values), 8)] {
				item, ok := value.(map[string]any)
				if !ok {
					continue
				}
				container := map[string]any{}
				if count, ok, _ := unstructured.NestedInt64(item, "restartCount"); ok {
					container["restartCount"] = count
				}
				for _, state := range []string{"waiting", "terminated"} {
					if reason, _, _ := unstructured.NestedString(item, "state", state, "reason"); safeReason.MatchString(reason) {
						container["reason"] = reason
					}
				}
				result = append(result, container)
			}
			out["containers"] = result
		}
	}
	return out
}

func projectEvent(obj *unstructured.Unstructured) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"type", "reason"} {
		if value, _, _ := unstructured.NestedString(obj.Object, key); safeReason.MatchString(value) {
			out[key] = value
		}
	}
	if value, ok, _ := unstructured.NestedInt64(obj.Object, "count"); ok {
		out["count"] = value
	}
	for _, key := range []string{"lastTimestamp", "eventTime", "firstTimestamp"} {
		if v, _, _ := unstructured.NestedString(obj.Object, key); v != "" {
			if stamp, err := time.Parse(time.RFC3339Nano, v); err == nil {
				out["time"] = stamp.UTC()
				break
			}
		}
	}
	if len(out) == 0 {
		out["status"] = "event"
	}
	return out
}
