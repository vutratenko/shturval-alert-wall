package analysis

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestExecutorRechecksPermissionAndWritesOnce(t *testing.T) {
	for _, mode := range []string{"allowed", "denied", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			replicas := int32(2)
			maxUnavailable := intstr.FromInt32(1)
			target := Target{Cluster: "pilot", Namespace: "apps", Name: "worker"}
			id := strings.Repeat("a", 32)
			deployment := appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apps", UID: "original", ResourceVersion: "1", Generation: 1},
				Spec: appsv1.DeploymentSpec{Replicas: &replicas,
					Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
						RollingUpdate: &appsv1.RollingUpdateDeployment{MaxUnavailable: &maxUnavailable}}},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 2, AvailableReplicas: 2},
			}
			patches := 0
			var mu sync.Mutex
			kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/apis/authorization.k8s.io/v1/subjectaccessreviews":
					var review authv1.SubjectAccessReview
					if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
						t.Error(err)
					}
					attr := review.Spec.ResourceAttributes
					if review.Spec.User != "operator" || attr == nil || attr.Name != "worker" || attr.Namespace != "apps" || attr.Group != "apps" {
						t.Errorf("bad review: %+v", review.Spec)
						w.WriteHeader(400)
						return
					}
					review.Status.Allowed = attr.Verb == "get" || (attr.Verb == "patch" && mode != "denied")
					_ = json.NewEncoder(w).Encode(review)
				case r.URL.Path == "/apis/apps/v1/namespaces/apps/deployments/worker":
					if r.Method == http.MethodPatch {
						patches++
						want := `{"metadata":{"resourceVersion":"1"},"spec":{"template":{"metadata":{"annotations":{"` + restartAnnotation + `":"` + id + `"}}}}}`
						raw, _ := io.ReadAll(r.Body)
						if string(raw) != want {
							t.Errorf("patch = %s, want %s", raw, want)
						}
						deployment.Spec.Template.Annotations = map[string]string{restartAnnotation: id}
						deployment.Generation++
					}
					_ = json.NewEncoder(w).Encode(deployment)
				default:
					http.NotFound(w, r)
				}
			}))
			defer kube.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{
				Host: kube.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json", AcceptContentTypes: "application/json"},
			})
			if err != nil {
				t.Fatal(err)
			}
			executor := httptest.NewServer((Executor{Kube: client, Token: "secret", Scope: target, Names: []string{"worker"}}).Handler())
			defer executor.Close()
			remote := ExecutorClient{URL: executor.URL, Token: "secret"}
			uid, expected, wantPatches := "original", "verifying", 1
			if mode == "denied" {
				expected, wantPatches = "denied", 0
			}
			if mode == "replaced" {
				uid, expected, wantPatches = "previous", "stale", 0
			}
			request := FixRequest{Target: target, Identity: Identity{User: "operator"}, ID: id,
				Plan: &Plan{Target: target, UID: uid, ResourceVersion: "1", ExpiresAt: time.Now().Add(time.Minute)}}
			for i := 0; i < 2; i++ {
				result, err := remote.Call(context.Background(), "apply", request)
				if err != nil || result.Status != expected {
					t.Fatalf("result = %+v, error = %v, want %q", result, err, expected)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if patches != wantPatches {
				t.Errorf("patches = %d, want %d", patches, wantPatches)
			}
		})
	}
}
