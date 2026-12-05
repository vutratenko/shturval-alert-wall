package analysis

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type mappingFixture struct {
	client.Reader
	config map[string]any
	err    error
}

func (f mappingFixture) Get(_ context.Context, key client.ObjectKey, dest client.Object, _ ...client.GetOption) error {
	if key.Name != InvestigationOIDCConfig || key.Namespace != "" {
		return errors.New("unexpected mapping request")
	}
	if f.err != nil {
		return f.err
	}
	obj := dest.(*unstructured.Unstructured)
	if obj.GetKind() != "NodeConfigItem" || obj.GetAPIVersion() != "node.shturval.tech/v1beta2" {
		return errors.New("unexpected mapping kind")
	}
	obj.Object["spec"] = map[string]any{"kubeapi": map[string]any{"oidc": f.config}}
	return nil
}

func TestInvestigationIdentityComesFromVerifiedSession(t *testing.T) {
	config := map[string]any{
		"issuerurl": "https://issuer.example.test", "usernameclaim": "sub", "groupsclaim": "claims",
		"usernameprefix": "shturval:", "groupsprefix": "shturval:", "clientid": "backend",
	}
	resolve := func(issuer, sub string, claims []string) (Identity, error) {
		return (OIDCMapper{Reader: mappingFixture{config: config}}).Resolve(context.Background(), issuer, sub, claims)
	}
	got, err := resolve("https://issuer.example.test", "operator", []string{"team", "team", "system:masters"})
	if err != nil || got.User != "shturval:operator" || len(got.Groups) != 3 ||
		got.Groups[1] != "shturval:team" || got.Groups[2] != "shturval:system:masters" {
		t.Fatalf("unexpected identity: %+v, %v", got, err)
	}
	if _, err := resolve("https://other.example.test", "operator", nil); !errors.Is(err, ErrIdentityMapping) {
		t.Fatalf("untrusted issuer was accepted: %v", err)
	}
	config["groupsprefix"] = ""
	if _, err := resolve("https://issuer.example.test", "operator", nil); !errors.Is(err, ErrIdentityMapping) {
		t.Fatalf("changed mapping was accepted: %v", err)
	}
	config["groupsprefix"] = "shturval:"
	config["requiredclaims"] = map[string]any{"tenant": "production"}
	if _, err := resolve("https://issuer.example.test", "operator", nil); !errors.Is(err, ErrIdentityMapping) {
		t.Fatalf("unverified claim requirement was accepted: %v", err)
	}
	if _, err := (OIDCMapper{Reader: mappingFixture{err: errors.New("API unavailable")}}).
		Resolve(context.Background(), "https://issuer.example.test", "operator", nil); !errors.Is(err, ErrIdentityMapping) {
		t.Fatalf("unavailable mapping was accepted: %v", err)
	}
}
