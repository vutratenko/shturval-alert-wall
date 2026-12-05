package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/source"
)

func (s *Server) investigateSelected(record *analysis.Record, alerts []model.Alert, session string) []model.Alert {
	a := s.Analyses
	if a.Reader == nil {
		return alerts
	}
	var legacy []model.Alert
	var namespaces []string
	groups := make(map[string][]model.Alert)
	for _, alert := range alerts {
		cluster, namespace := alert.Labels["cluster"], alert.Labels["namespace"]
		if !investigationScope(*record, cluster, namespace, a.ReaderCluster) {
			legacy = append(legacy, alert)
			continue
		}
		if groups[namespace] == nil {
			namespaces = append(namespaces, namespace)
		}
		groups[namespace] = append(groups[namespace], alert)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 90*time.Second)
	defer cancel()
	for _, namespace := range namespaces {
		current := analysis.Investigation{Cluster: a.ReaderCluster, Namespace: namespace, Status: "analyzing"}
		for i, alert := range groups[namespace] {
			detail := incidentEvidence(alert)
			if alert.Alertname != "KubeHpaMaxedOut" && alert.Labels["job"] != "kube-state-metrics" && alert.Labels["pod"] != "" {
				detail += ". Pod: " + bounded(alert.Labels["pod"], 192)
			}
			current.Evidence = append(current.Evidence, analysis.Evidence{
				ID: fmt.Sprintf("alert-%d", i+1), Kind: "alert", Title: bounded(alert.Alertname, 128), Detail: detail,
			})
		}
		record.Investigations = append(record.Investigations, current)
		run := &record.Investigations[len(record.Investigations)-1]
		s.saveInvestigation(*record)
		s.investigate(ctx, record, run, session)
		s.saveInvestigation(*record)
	}
	return legacy
}

func investigationScope(record analysis.Record, cluster, namespace, readerCluster string) bool {
	return cluster != "" && cluster == readerCluster && analysis.ValidInvestigationNamespace(namespace) &&
		slices.Contains(record.Scopes, authorization.Scope{Cluster: cluster, Namespace: namespace})
}

func (s *Server) saveInvestigation(record analysis.Record) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(s.Analyses.ctx), 3*time.Second)
	defer stop()
	if _, err := s.Analyses.store.Transition(ctx, record, "analyzing"); err != nil {
		slog.Error("store investigation step", "id", record.ID, "err", err)
	}
}

func (s *Server) investigationIdentity(ctx context.Context, record analysis.Record, session string) (analysis.Identity, string) {
	a := s.Analyses
	if s.OIDCIdentity == nil || session == "" || s.Policy == nil {
		return analysis.Identity{}, "access_denied"
	}
	issuer, subject, claims, ok := s.OIDCIdentity(session)
	if !ok || subject == "" || subject != record.Owner || s.Policy.Refresh(ctx) != nil {
		return analysis.Identity{}, "access_denied"
	}
	access, _, status := s.access(session)
	if status != http.StatusOK || !canReadAnalysis(access, record) {
		return analysis.Identity{}, "access_denied"
	}
	if a.ResolveInvestigationIdentity == nil {
		return analysis.Identity{}, "identity_unavailable"
	}
	identity, err := a.ResolveInvestigationIdentity(ctx, issuer, subject, claims)
	if err != nil {
		return analysis.Identity{}, "identity_unavailable"
	}
	return identity, ""
}

func (s *Server) canReadInvestigations(ctx context.Context, record analysis.Record, session string) bool {
	a := s.Analyses
	for _, run := range record.Investigations {
		if len(run.Checks) == 0 {
			continue
		}
		cluster := run.Cluster
		if cluster == "" {
			cluster = a.ReaderCluster
		}
		if a.Reader == nil || !investigationScope(record, cluster, run.Namespace, a.ReaderCluster) {
			return false
		}
		identity, reason := s.investigationIdentity(ctx, record, session)
		if reason != "" || a.Reader.Authorize(ctx, analysis.ReadRequest{
			Identity: identity, Namespace: run.Namespace, Checks: run.Checks,
		}) != nil {
			return false
		}
	}
	return true
}

func (s *Server) investigate(ctx context.Context, record *analysis.Record, run *analysis.Investigation, session string) {
	a := s.Analyses
	seed := append([]analysis.Evidence{}, run.Evidence...)
	input := analysis.StepRequest{Namespace: run.Namespace, Evidence: seed}
	run.Status, run.Reason = "partial", "budget_exhausted"
	budget := 10
	final := false
	for turn := 0; turn < 6; turn++ {
		if ctx.Err() != nil {
			run.Reason = "timeout"
			return
		}
		identity, reason := s.investigationIdentity(ctx, *record, session)
		if reason != "" {
			run.Reason = reason
			return
		}
		if len(run.Checks) > 0 && a.Reader.Authorize(ctx, analysis.ReadRequest{
			Namespace: run.Namespace, Identity: identity, Checks: run.Checks,
		}) != nil {
			run.Reason = "access_denied"
			return
		}
		input.Final = turn == 5 || final
		result, err := a.planner.Step(ctx, input)
		if err != nil {
			run.Reason = "planner_unavailable"
			if ctx.Err() != nil {
				run.Reason = "timeout"
			}
			return
		}
		if result.Reason != "" {
			run.Reason = result.Reason
			return
		}
		if result.Tool == nil {
			if strings.TrimSpace(result.Text) == "" {
				run.Reason = "protocol_error"
				return
			}
			run.Text, run.Status, run.Reason = bounded(result.Text, 8000), "ready", ""
			return
		}
		if input.Final || result.ID == "" || slices.ContainsFunc(input.History, func(exchange analysis.Exchange) bool { return exchange.ID == result.ID }) {
			run.Reason = "protocol_error"
			return
		}
		identity, reason = s.investigationIdentity(ctx, *record, session)
		if reason != "" {
			run.Reason = reason
			return
		}
		tool := *result.Tool
		cost := map[string]int{"get_resource": 1, "list_related": 3, "list_events": 2, "query_metric": 4}[tool.Name]
		if cost == 0 {
			run.Reason = "protocol_error"
			return
		}
		if cost > budget {
			final = true
			continue
		}
		budget -= cost
		final = budget == 0
		items, checks, err := s.readInvestigation(ctx, run.Namespace, identity, tool)
		step := analysis.InvestigationStep{Tool: tool, Status: "ok"}
		reply := ""
		if errors.Is(err, analysis.ErrReadDenied) {
			step.Status, reply = "access_denied", "Чтение запрещено."
		} else if err != nil {
			step.Status, reply = "unavailable", "Источник недоступен."
		} else {
			for _, check := range checks {
				if !slices.Contains(run.Checks, check) {
					run.Checks = append(run.Checks, check)
				}
			}
			raw, _ := json.Marshal(items)
			evidence := analysis.Evidence{
				ID: fmt.Sprintf("step-%d", turn+1), Kind: "tool", Title: tool.Kind + " " + tool.Resource,
				Detail: bounded(string(raw), 3500),
			}
			run.Evidence = append(run.Evidence, evidence)
			reply = "[" + evidence.ID + "] " + evidence.Detail
		}
		run.Steps = append(run.Steps, step)
		input.History = append(input.History, analysis.Exchange{ID: result.ID, Tool: tool, Result: reply})
		run.Status = "analyzing"
		s.saveInvestigation(*record)
		run.Status = "partial"
	}
}

func (s *Server) readInvestigation(ctx context.Context, namespace string, identity analysis.Identity, tool analysis.Tool) ([]map[string]any, []analysis.PermissionCheck, error) {
	a := s.Analyses
	in := analysis.ReadRequest{Namespace: namespace, Identity: identity, Tool: tool}
	if tool.Name != "query_metric" {
		out, err := a.Reader.Read(ctx, in)
		return out.Items, out.Checks, err
	}
	if tool.Kind != "HPA" && tool.Kind != "Pod" {
		return nil, nil, analysis.ErrReadDenied
	}
	in.Tool.Name = "get_resource"
	seen, err := a.Reader.Read(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	if s.SelectURL == "" {
		return nil, nil, errors.New("metrics unavailable")
	}
	now := time.Now()
	alert := model.Alert{StartsAt: now, Labels: map[string]string{"cluster": a.ReaderCluster, "namespace": namespace}}
	if tool.Kind == "HPA" {
		alert.Alertname = "KubeHpaMaxedOut"
		alert.Labels["horizontalpodautoscaler"] = tool.Resource
	} else {
		alert.Labels["pod"] = tool.Resource
	}
	metricCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	samples, err := source.QueryScopedContext(metricCtx, s.SelectURL, s.HTTPClient, alert, now, false)
	if err != nil && len(samples.Samples) == 0 {
		return nil, nil, err
	}
	items := make([]map[string]any, 0, len(samples.Samples))
	for _, sample := range samples.Samples {
		items = append(items, map[string]any{"metric": sample.Name, "before": sample.Before, "after": sample.After})
	}
	return items, seen.Checks, nil
}
