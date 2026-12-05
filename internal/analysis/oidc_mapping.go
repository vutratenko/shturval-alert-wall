package analysis

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const InvestigationOIDCConfig = "controlplane-oidc-nci"
const identityPrefix = "shturval:"

var ErrIdentityMapping = errors.New("investigation OIDC mapping unavailable or unsupported")

// OIDCMapper reads the cluster's trusted mapping on demand. A stale copy
// must never be used after the source becomes unavailable or changes.
type OIDCMapper struct{ Reader client.Reader }

func (m OIDCMapper) Resolve(ctx context.Context, issuer, subject string, claims []string) (Identity, error) {
	if m.Reader == nil || issuer == "" || !validIdentityPart(subject) || len(claims) > 39 {
		return Identity{}, ErrIdentityMapping
	}
	var object unstructured.Unstructured
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "node.shturval.tech", Version: "v1beta2", Kind: "NodeConfigItem"})
	if err := m.Reader.Get(ctx, client.ObjectKey{Name: InvestigationOIDCConfig}, &object); err != nil || object.GetDeletionTimestamp() != nil {
		return Identity{}, ErrIdentityMapping
	}
	kubeAPI, _, err := unstructured.NestedMap(object.Object, "spec", "kubeapi")
	if err != nil || kubeAPI["authenticationConfiguration"] != nil {
		return Identity{}, ErrIdentityMapping
	}
	oidc, ok := kubeAPI["oidc"].(map[string]any)
	if !ok {
		return Identity{}, ErrIdentityMapping
	}
	expectedFields := map[string]string{
		"issuerurl": issuer, "usernameclaim": "sub", "groupsclaim": "claims",
		"usernameprefix": identityPrefix, "groupsprefix": identityPrefix, "clientid": "backend",
	}
	for field, expected := range expectedFields {
		value, _ := oidc[field].(string)
		if value != expected {
			return Identity{}, ErrIdentityMapping
		}
	}
	for field := range oidc {
		if _, supported := expectedFields[field]; !supported && field != "cafile" {
			return Identity{}, ErrIdentityMapping
		}
	}
	identity := Identity{User: identityPrefix + subject, Groups: []string{"system:authenticated"}}
	for _, claim := range claims {
		if !validIdentityPart(claim) {
			return Identity{}, ErrIdentityMapping
		}
		group := identityPrefix + claim
		if !slices.Contains(identity.Groups, group) {
			identity.Groups = append(identity.Groups, group)
		}
	}
	return identity, nil
}

func validIdentityPart(value string) bool {
	return value != "" && len(value) <= 256 && !strings.ContainsFunc(value, unicode.IsControl)
}
