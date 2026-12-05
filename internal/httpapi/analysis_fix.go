package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/auth"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

func (s *Server) fixIdentity(owner, session string) (analysis.Identity, bool) {
	return s.mappedIdentity(owner, session, s.Analyses.Users, s.Analyses.Groups)
}

func (s *Server) mappedIdentity(owner, session string, users, groups map[string]string) (analysis.Identity, bool) {
	sub, claims, ok := s.Identity(session)
	user := users[owner]
	if !ok || sub != owner || user == "" || strings.HasPrefix(user, "system:") {
		return analysis.Identity{}, false
	}
	id := analysis.Identity{User: user, Groups: []string{"system:authenticated"}}
	for _, claim := range claims {
		if group := groups[claim]; group != "" && !strings.HasPrefix(group, "system:") && !slices.Contains(id.Groups, group) {
			id.Groups = append(id.Groups, group)
		}
	}
	return id, true
}

func deploymentTarget(fix *analysis.ExecutorClient, alerts []model.Alert) (analysis.Target, bool) {
	target := analysis.Target{}
	if fix == nil || len(alerts) == 0 {
		return target, false
	}
	for _, alert := range alerts {
		// Configure this label only in the trusted monitoring pipeline.
		next := analysis.Target{Cluster: alert.Labels["cluster"], Namespace: alert.Labels["namespace"], Name: alert.Labels["alert_wall_restart_deployment"]}
		if next.Cluster != fix.Cluster || next.Namespace != fix.Namespace || next.Name == "" ||
			(target.Name != "" && next != target) {
			return analysis.Target{}, false
		}
		target = next
	}
	return target, true
}

func (s *Server) inspectDeployment(ctx context.Context, owner, session string, alerts []model.Alert) *analysis.Plan {
	fix := s.Analyses.Fix
	target, ok := deploymentTarget(fix, alerts)
	if !ok {
		return nil
	}
	identity, ok := s.fixIdentity(owner, session)
	if !ok {
		return nil
	}
	res, err := fix.Call(ctx, "inspect", analysis.FixRequest{Target: target, Identity: identity})
	if err != nil || !res.CanFix || res.Plan == nil || res.Plan.Target != target || res.Plan.UID == "" || res.Plan.ResourceVersion == "" {
		return nil
	}
	return res.Plan
}

func (s *Server) canOfferFix(r *http.Request, record analysis.Record) bool {
	fix := s.Analyses.Fix
	if fix == nil {
		return false
	}
	identity, ok := s.fixIdentity(record.Owner, auth.SessionID(r.Context()))
	if !ok {
		return false
	}
	result, err := fix.Call(r.Context(), "inspect", analysis.FixRequest{Target: record.Plan.Target, Identity: identity})
	return err == nil && result.CanFix && result.Plan != nil &&
		result.Plan.Target == record.Plan.Target && result.Plan.UID == record.Plan.UID &&
		result.Plan.ResourceVersion == record.Plan.ResourceVersion
}

func (s *Server) approveAnalysis(w http.ResponseWriter, r *http.Request) {
	_, owner, ok := s.analysisAccess(w, r)
	if !ok {
		return
	}
	a := s.Analyses
	if a.Fix == nil {
		http.NotFound(w, r)
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Header.Get("Origin") != a.Origin || a.Origin == "" || mediaType != "application/json" {
		http.Error(w, "invalid origin or content type", http.StatusForbidden)
		return
	}
	var body struct{ PlanHash string }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid plan", http.StatusBadRequest)
		return
	}
	record, err := a.store.Get(r.Context(), r.PathValue("id"), owner)
	if err != nil || record.Plan == nil || body.PlanHash != record.Plan.Hash(record.ID) {
		http.NotFound(w, r)
		return
	}
	session := auth.SessionID(r.Context())
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	if err := s.Policy.Refresh(ctx); err != nil {
		http.Error(w, "authorization unavailable", http.StatusServiceUnavailable)
		return
	}
	access, _, status := s.access(session)
	id, mapped := s.fixIdentity(owner, session)
	if status != http.StatusOK || !mapped || !canReadAnalysis(access, record) {
		http.Error(w, "access denied", http.StatusForbidden)
		return
	}
	if record.Status != "ready" {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": record.Status})
		return
	}
	snapshot := s.Hub.Snapshot()
	alerts, visible := scopedAlerts(snapshot, access, record.Refs)
	target, resolved := deploymentTarget(a.Fix, alerts)
	if !visible || !resolved || target != record.Plan.Target || time.Since(snapshot.GeneratedAt) > 30*time.Second ||
		time.Now().After(record.Plan.ExpiresAt) {
		http.Error(w, "plan is stale", http.StatusConflict)
		return
	}
	record.Status, record.FixAt = "applying", time.Now().UTC()
	claimed, err := a.store.Transition(ctx, record, "ready")
	if err != nil {
		http.Error(w, "analysis unavailable", http.StatusServiceUnavailable)
		return
	}
	if !claimed {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "applying"})
		return
	}
	res, err := a.Fix.Call(ctx, "apply", analysis.FixRequest{Target: target, Identity: id, Plan: record.Plan, ID: record.ID})
	record.Status = "unconfirmed"
	if err == nil && res.Status != "" {
		record.Status = res.Status
	}
	slog.Info("analysis fix result", "id", record.ID, "subject", owner, "actor", id.User,
		"planHash", body.PlanHash, "cluster", target.Cluster, "namespace", target.Namespace,
		"deployment", target.Name, "status", record.Status)
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	if _, err := a.store.Transition(save, record, "applying"); err != nil {
		http.Error(w, "could not save execution result", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": record.Status})
}

func (s *Server) refreshFix(r *http.Request, record *analysis.Record) {
	if s.Analyses.Fix == nil || record.Plan == nil {
		return
	}
	identity, ok := s.fixIdentity(record.Owner, auth.SessionID(r.Context()))
	if !ok {
		return
	}
	result, err := s.Analyses.Fix.Call(r.Context(), "verify", analysis.FixRequest{
		Target: record.Plan.Target, Identity: identity, Plan: record.Plan, ID: record.ID,
	})
	if err == nil && result.Status != "" && result.Status != record.Status {
		previous := record.Status
		next := *record
		next.Status = result.Status
		if changed, err := s.Analyses.store.Transition(r.Context(), next, previous); err == nil && changed {
			*record = next
		}
	}
}

func fixAlertState(snapshot model.Snapshot, refs []analysis.Ref, cluster string) string {
	if time.Since(snapshot.GeneratedAt) > 30*time.Second {
		return "unknown"
	}
	unknown := false
	for _, ref := range refs {
		if alert, ok := findAlert(snapshot, ref.Source, ref.Fingerprint); ok && alert.Labels["cluster"] == cluster && alert.StartsAt.Equal(ref.StartsAt) {
			return "firing"
		}
		healthy := slices.ContainsFunc(snapshot.Clusters, func(row model.ClusterSummary) bool {
			return ownedBy(row, ref.Source) && row.Reachable && row.Name == cluster
		})
		unknown = unknown || !healthy
	}
	if unknown {
		return "unknown"
	}
	return "resolved"
}
