package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	authclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
)

func TestReaderRejectsUnknownToolsAndNamespaces(t *testing.T) {
	server := httptest.NewServer((Reader{Token: "test"}).Handler())
	defer server.Close()
	reader := ReaderClient{URL: server.URL, Token: "test"}
	for _, input := range []ReadRequest{
		{Namespace: "", Identity: Identity{User: "shturval:reader"}, Tool: Tool{Name: "get_resource", Kind: "Pod", Resource: "example"}},
		{Namespace: "pilot", Identity: Identity{User: "shturval:reader"}, Tool: Tool{Name: "get_resource", Kind: "Secret", Resource: "example"}},
		{Namespace: "pilot", Identity: Identity{User: "shturval:reader"}, Tool: Tool{Name: "delete", Kind: "Pod", Resource: "example"}},
		{Namespace: "pilot", Identity: Identity{User: "system:admin"}, Tool: Tool{Name: "get_resource", Kind: "Pod", Resource: "example"}},
	} {
		if _, err := reader.Read(context.Background(), input); !errors.Is(err, ErrReadDenied) {
			t.Fatalf("unsafe request was not denied: %+v, %v", input, err)
		}
	}
}

func TestReaderFollowsHPAAndChecksBothResources(t *testing.T) {
	var actions []string
	var mu sync.Mutex
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/authorization.k8s.io/v1/namespaces/pilot/localsubjectaccessreviews":
			var check authv1.LocalSubjectAccessReview
			if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			attr := check.Spec.ResourceAttributes
			if attr == nil || attr.Namespace != "pilot" || attr.Verb != "get" || check.Spec.User != "operator" {
				t.Errorf("incorrect access review: %+v", check.Spec)
				w.WriteHeader(400)
				return
			}
			actions = append(actions, "review "+attr.Resource)
			check.Status.Allowed = true
			check.APIVersion, check.Kind = "authorization.k8s.io/v1", "LocalSubjectAccessReview"
			_ = json.NewEncoder(w).Encode(check)
		case "/apis/autoscaling/v2/namespaces/pilot/horizontalpodautoscalers/worker":
			actions = append(actions, "get hpa")
			_, _ = w.Write([]byte(`{"apiVersion":"autoscaling/v2","kind":"HorizontalPodAutoscaler","metadata":{"name":"worker"},"spec":{"scaleTargetRef":{"kind":"Deployment","name":"worker"}}}`))
		case "/apis/apps/v1/namespaces/pilot/deployments/worker":
			actions = append(actions, "get deployment")
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"worker","annotations":{"hidden":"token"}},"status":{"readyReplicas":1}}`))
		case "/apis/authorization.k8s.io/v1/namespaces/restricted/localsubjectaccessreviews":
			var check authv1.LocalSubjectAccessReview
			if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if check.Spec.ResourceAttributes == nil || check.Spec.ResourceAttributes.Namespace != "restricted" ||
				check.Spec.User != "operator" {
				t.Errorf("incorrect access review: %+v", check.Spec)
			}
			actions = append(actions, "review restricted")
			check.Status.Denied = true
			check.APIVersion, check.Kind = "authorization.k8s.io/v1", "LocalSubjectAccessReview"
			_ = json.NewEncoder(w).Encode(check)
		default:
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer kube.Close()
	config := &rest.Config{Host: kube.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json", AcceptContentTypes: "application/json"}}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := authclient.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	reader := Reader{Kube: dyn, Auth: auth}
	output, err := reader.read(context.Background(), ReadRequest{
		Namespace: "pilot", Identity: Identity{User: "operator"}, Tool: Tool{Name: "list_related", Kind: "HPA", Resource: "worker"},
	})
	denied, denyErr := reader.read(context.Background(), ReadRequest{
		Namespace: "restricted", Identity: Identity{User: "operator"}, Tool: Tool{Name: "get_resource", Kind: "HPA", Resource: "worker"},
	})
	expect := []string{"review horizontalpodautoscalers", "get hpa", "review deployments", "get deployment", "review restricted"}
	mu.Lock()
	defer mu.Unlock()
	if err != nil || !reflect.DeepEqual(actions, expect) || len(output.Items) != 1 ||
		output.Items[0]["readyReplicas"] != int64(1) || len(output.Checks) != 2 {
		t.Fatalf("read = %+v, actions = %v, error = %v", output, actions, err)
	}
	if !errors.Is(denyErr, ErrReadDenied) || len(denied.Items) != 0 {
		t.Fatalf("restricted read = %+v, error = %v", denied, denyErr)
	}
}

func TestResourceProjectionKeepsStatusAndDropsSensitiveFields(t *testing.T) {
	object := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "worker", "annotations": map[string]any{"private": "credential"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"env": "sensitive"}}},
		"status":   map[string]any{"phase": "Running", "message": "sensitive"},
	}}
	projected := projectResource("Pod", &object)
	if projected["name"] != "worker" || projected["phase"] != "Running" || len(projected) != 3 {
		t.Fatalf("unexpected projection: %+v", projected)
	}
}
