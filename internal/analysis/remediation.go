package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

const restartAnnotation = "alert-wall.shturval.tech/restart-request"

type Target struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type Plan struct {
	Target
	UID             string    `json:"uid"`
	ResourceVersion string    `json:"resourceVersion"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

func (p Plan) Hash(id string) string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(append([]byte(id), raw...))
	return hex.EncodeToString(sum[:])
}

type Identity struct {
	User   string   `json:"user"`
	Groups []string `json:"groups,omitempty"`
}

type FixRequest struct {
	Target
	Identity
	Plan *Plan  `json:"plan,omitempty"`
	ID   string `json:"id,omitempty"`
}

type FixResult struct {
	Plan   *Plan  `json:"plan,omitempty"`
	Status string `json:"status,omitempty"`
	CanFix bool   `json:"canFix,omitempty"`
}

type ExecutorClient struct {
	URL, Token, Cluster, Namespace string
}

func (c ExecutorClient) Call(ctx context.Context, action string, body FixRequest) (FixResult, error) {
	var out FixResult
	raw, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/"+action, bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: internalTransport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return out, errors.New("executor rejected request")
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&out)
	return out, err
}

type Executor struct {
	Kube  kubernetes.Interface
	Token string
	Scope Target
	Names []string
}

func (e Executor) Handler() http.Handler {
	m := http.NewServeMux()
	for _, action := range []string{"inspect", "apply", "verify"} {
		m.HandleFunc("POST /"+action, func(w http.ResponseWriter, r *http.Request) {
			e.handle(w, r, action)
		})
	}
	return m
}

func (e Executor) handle(w http.ResponseWriter, r *http.Request, action string) {
	if e.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+e.Token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body FixRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF ||
		body.Cluster != e.Scope.Cluster || body.Namespace != e.Scope.Namespace ||
		!slices.Contains(e.Names, body.Name) || body.User == "" || strings.HasPrefix(body.User, "system:") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	if !e.allowed(ctx, body, "get") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	deployments := e.Kube.AppsV1().Deployments(body.Namespace)
	deployment, err := deployments.Get(ctx, body.Name, metav1.GetOptions{})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var out FixResult
	switch action {
	case "inspect":
		out.CanFix = eligible(deployment) && e.allowed(ctx, body, "patch")
		out.Plan = &Plan{Target: body.Target, UID: string(deployment.UID), ResourceVersion: deployment.ResourceVersion}
	case "apply", "verify":
		if body.Plan == nil || body.Plan.Target != body.Target || len(body.ID) != 32 || body.Plan.UID != string(deployment.UID) {
			out.Status = "stale"
			break
		}
		if deployment.Spec.Template.Annotations[restartAnnotation] == body.ID {
			out.Status = rolloutStatus(deployment)
			break
		}
		if action == "verify" {
			out.Status = "unconfirmed"
			break
		}
		if !e.allowed(ctx, body, "patch") {
			out.Status = "denied"
			break
		}
		if time.Now().After(body.Plan.ExpiresAt) || deployment.ResourceVersion != body.Plan.ResourceVersion || !eligible(deployment) {
			out.Status = "stale"
			break
		}
		// The API server rejects this merge patch if resourceVersion changed after GET.
		patch, _ := json.Marshal(map[string]any{
			"metadata": map[string]string{"resourceVersion": body.Plan.ResourceVersion},
			"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
				"annotations": map[string]string{restartAnnotation: body.ID},
			}}},
		})
		_, err := deployments.Patch(ctx, body.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		switch {
		case err == nil:
			out.Status = "verifying"
		case apierrors.IsConflict(err), apierrors.IsNotFound(err):
			out.Status = "stale"
		case apierrors.IsForbidden(err), apierrors.IsInvalid(err):
			out.Status = "denied"
		default:
			out.Status = "unconfirmed"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (e Executor) allowed(ctx context.Context, body FixRequest, verb string) bool {
	review, err := e.Kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{
		Spec: authv1.SubjectAccessReviewSpec{
			User: body.User, Groups: body.Groups,
			ResourceAttributes: &authv1.ResourceAttributes{
				Verb: verb, Group: "apps", Version: "v1", Resource: "deployments",
				Namespace: body.Namespace, Name: body.Name,
			},
		},
	}, metav1.CreateOptions{})
	return err == nil && review.Status.Allowed && !review.Status.Denied && review.Status.EvaluationError == ""
}

func eligible(d *appsv1.Deployment) bool {
	if d.Spec.Replicas == nil || d.Spec.Strategy.RollingUpdate == nil || d.Spec.Strategy.RollingUpdate.MaxUnavailable == nil {
		return false
	}
	unavailable, err := intstr.GetScaledValueFromIntOrPercent(d.Spec.Strategy.RollingUpdate.MaxUnavailable, int(*d.Spec.Replicas), false)
	return d.DeletionTimestamp == nil && !d.Spec.Paused && *d.Spec.Replicas >= 2 &&
		err == nil && unavailable >= 0 && unavailable <= 1 &&
		d.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType &&
		d.Status.ObservedGeneration == d.Generation && d.Status.UpdatedReplicas == *d.Spec.Replicas &&
		d.Status.AvailableReplicas >= *d.Spec.Replicas-1
}

func rolloutStatus(d *appsv1.Deployment) string {
	if d.Status.ObservedGeneration == d.Generation && d.Spec.Replicas != nil &&
		d.Status.UpdatedReplicas == *d.Spec.Replicas && d.Status.AvailableReplicas == *d.Spec.Replicas {
		return "succeeded"
	}
	for _, cond := range d.Status.Conditions {
		if d.Status.ObservedGeneration == d.Generation && cond.Reason == "ProgressDeadlineExceeded" {
			return "rollout_failed"
		}
	}
	return "verifying"
}
