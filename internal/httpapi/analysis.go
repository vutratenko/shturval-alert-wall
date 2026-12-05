package httpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/auth"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/source"
)

type Analyses struct {
	store                        *analysis.Store
	planner                      analysis.Planner
	ctx                          context.Context
	slots                        chan struct{}
	Fix                          *analysis.ExecutorClient
	Users                        map[string]string
	Groups                       map[string]string
	Origin                       string
	InvestigationEnabled         bool
	Reader                       *analysis.ReaderClient
	ReaderCluster                string
	ResolveInvestigationIdentity func(context.Context, string, string, []string) (analysis.Identity, error)
}

func NewAnalyses(ctx context.Context, store *analysis.Store, planner analysis.Planner) *Analyses {
	return &Analyses{store: store, planner: planner, ctx: ctx, slots: make(chan struct{}, 2)}
}

func scopedAlerts(snap model.Snapshot, access authorization.Access, refs []analysis.Ref) ([]model.Alert, bool) {
	if len(refs) == 0 || len(refs) > 20 {
		return nil, false
	}
	var selected []model.Alert
	var cluster string
	for i, ref := range refs {
		if ref.Source == "" || ref.Fingerprint == "" || ref.StartsAt.IsZero() ||
			slices.ContainsFunc(refs[:i], func(prior analysis.Ref) bool {
				return prior.Source == ref.Source && prior.Fingerprint == ref.Fingerprint && prior.StartsAt.Equal(ref.StartsAt)
			}) {
			return nil, false
		}
		var matches []model.Alert
		for _, row := range snap.Clusters {
			if !row.Reachable || !ownedBy(row, ref.Source) {
				continue
			}
			add := func(alert model.Alert) {
				if alert.Fingerprint == ref.Fingerprint && alert.StartsAt.Equal(ref.StartsAt) && access.CanRead(alert) {
					matches = append(matches, alert)
				}
			}
			for _, alert := range row.Alerts {
				add(alert)
			}
			for _, alert := range row.Silenced {
				add(alert.Alert)
			}
		}
		if len(matches) != 1 {
			return nil, false
		}
		id := matches[0].Labels["cluster"]
		if id == "" || id == "unknown" || (cluster != "" && cluster != id) {
			return nil, false
		}
		cluster = id
		selected = append(selected, matches[0])
	}
	return selected, true
}

func (s *Server) analysisAccess(w http.ResponseWriter, r *http.Request) (authorization.Access, string, bool) {
	if s.Analyses == nil || s.Policy == nil {
		http.NotFound(w, r)
		return authorization.Access{}, "", false
	}
	access, _, ok := s.requireAccess(w, r)
	if !ok {
		return access, "", false
	}
	owner, _, ok := s.Identity(auth.SessionID(r.Context()))
	if !ok || owner == "" {
		http.Error(w, "session unavailable", http.StatusUnauthorized)
		return access, "", false
	}
	return access, owner, true
}

func (s *Server) startAnalysis(w http.ResponseWriter, r *http.Request) {
	access, owner, ok := s.analysisAccess(w, r)
	if !ok {
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var body struct{ Alerts []analysis.Ref }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid alert selection", http.StatusBadRequest)
		return
	}
	snapshot := s.Hub.Snapshot()
	alerts, ok := scopedAlerts(snapshot, access, body.Alerts)
	if !ok || time.Since(snapshot.GeneratedAt) > 30*time.Second {
		http.Error(w, "alert selection unavailable", http.StatusNotFound)
		return
	}
	a := s.Analyses
	select {
	case a.slots <- struct{}{}:
	default:
		http.Error(w, "analysis capacity reached", http.StatusTooManyRequests)
		return
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	record := analysis.Record{ID: hex.EncodeToString(id[:]), Owner: owner, Refs: body.Alerts, CreatedAt: time.Now().UTC(), Status: "analyzing"}
	for _, alert := range alerts {
		record.Scopes = append(record.Scopes, authorization.Scope{Cluster: alert.Labels["cluster"], Namespace: alert.Labels["namespace"]})
	}
	if err := a.store.Create(r.Context(), record); err != nil {
		<-a.slots
		http.Error(w, "analysis unavailable", http.StatusServiceUnavailable)
		return
	}
	go s.runAnalysis(record, alerts, access, auth.SessionID(r.Context()))
	writeJSON(w, http.StatusAccepted, map[string]string{"id": record.ID})
}

func (s *Server) runAnalysis(r analysis.Record, alerts []model.Alert, access authorization.Access, sessionID string) {
	a := s.Analyses
	defer func() { <-a.slots }()
	if a.InvestigationEnabled {
		alerts = s.investigateSelected(&r, alerts, sessionID)
	}
	if len(alerts) != 0 {
		ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
		s.runLegacyAnalysis(ctx, &r, alerts, access, sessionID)
		cancel()
	}
	if len(r.Investigations) != 0 {
		r.Status = "ready"
		r.Plan = nil
	}
	if r.Status != "ready" {
		r.Evidence = nil
	}
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(a.ctx), 3*time.Second)
	defer stop()
	if err := a.store.Complete(saveCtx, r); err != nil {
		slog.Error("store analysis result", "id", r.ID, "err", err)
	}
}

func (s *Server) runLegacyAnalysis(ctx context.Context, r *analysis.Record, alerts []model.Alert, access authorization.Access, sessionID string) {
	a := s.Analyses
	var limitations []string
	for i, alert := range alerts {
		r.Evidence = append(r.Evidence, analysis.Evidence{ID: fmt.Sprintf("alert-%d", i+1), Kind: "alert",
			Title:  bounded(alert.Alertname, 128),
			Detail: incidentEvidence(alert)})
	}
	if s.SelectURL != "" {
		for i, alert := range alerts {
			if i == 3 {
				limitations = append(limitations, "Метрики собраны для первых трёх алертов.")
				break
			}
			includeNode := access.CanReadCluster(alert.Labels["cluster"])
			queryCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			data, err := source.QueryScopedContext(queryCtx, s.SelectURL, s.HTTPClient, alert, time.Now(), includeNode)
			stop()
			if err != nil {
				limitations = append(limitations, "Часть запросов к источнику метрик завершилась ошибкой.")
			}
			for j, sample := range data.Samples {
				if includeNode && (sample.Name == "нода Ready" || alert.Alertname == "ChallengerProdTlsExpiringSoon") {
					r.Scopes = append(r.Scopes, authorization.Scope{Cluster: alert.Labels["cluster"]})
				}
				detail := sample.After
				if sample.Before != "" && sample.Before != sample.After {
					detail = sample.Before + " → " + sample.After
				}
				r.Evidence = append(r.Evidence, analysis.Evidence{ID: fmt.Sprintf("metric-%d-%d", i+1, j+1),
					Kind: "metric", Title: fmt.Sprintf("%s · алерт %d", sample.Name, i+1), Detail: detail})
			}
		}
	} else {
		limitations = append(limitations, "Источник метрик не настроен.")
	}
	r.Status = "failed"
	current, _, status := s.access(sessionID)
	if status == http.StatusOK && canReadAnalysis(current, *r) {
		var plan *analysis.Plan
		if len(r.Investigations) == 0 {
			plan = s.inspectDeployment(ctx, r.Owner, sessionID, alerts)
		}
		if plan != nil {
			r.Evidence = append(r.Evidence, analysis.Evidence{ID: "deployment-1", Kind: "deployment",
				Title: "Deployment", Detail: "Разрешённая цель в пилотном namespace проходит предварительные проверки rollout."})
		}
		if report, err := a.planner.Analyze(ctx, r.Evidence); err == nil {
			for _, item := range limitations {
				if !slices.Contains(report.Limitations, item) {
					report.Limitations = append(report.Limitations, item)
				}
			}
			r.Report, r.Status = &report, "ready"
			if plan != nil && report.RecommendRestart {
				plan.ExpiresAt = time.Now().UTC().Add(10 * time.Minute)
				r.Plan = plan
			}
		} else if report := incidentFallback(alerts, r.Evidence); report != nil {
			r.Report, r.Status = report, "ready"
		}
	}
}

func incidentFallback(alerts []model.Alert, evidence []analysis.Evidence) *analysis.Report {
	report := &analysis.Report{Limitations: []string{"Модель не вернула пригодный ответ. Показаны наблюдения мониторинга."}}
	var summaries []string
	for i, alert := range alerts {
		target := bounded(source.IncidentTarget(alert), 192)
		if target == "" {
			continue
		}
		switch alert.Alertname {
		case "KubeHpaMaxedOut":
			summaries = append(summaries, "Правило сообщило, что HPA "+target+" достиг лимита реплик.")
			report.NextChecks = append(report.NextChecks, "Сверить метрики, по которым масштабируется HPA, задержки и ошибки сервиса за тот же период.")
		case "ChallengerProdTlsExpiringSoon":
			summaries = append(summaries, "Правило сообщило о скором истечении TLS-сертификата для "+target+".")
			report.NextChecks = append(report.NextChecks, "Проверить состояние продления сертификата и сверить срок, который видит HTTPS-проба.")
		default:
			continue
		}
		prefix := fmt.Sprintf("metric-%d-", i+1)
		for _, item := range evidence {
			if item.Kind == "metric" && strings.HasPrefix(item.ID, prefix) {
				report.Findings = append(report.Findings, analysis.Finding{EvidenceID: item.ID, Text: item.Title + ": " + item.Detail})
			}
		}
		if len(summaries) == 2 {
			break
		}
	}
	if len(summaries) == 0 {
		return nil
	}
	report.Summary = strings.Join(summaries, " ")
	return report
}

// Only send structured target identity and known rule semantics to the model.
func incidentEvidence(alert model.Alert) string {
	detail := fmt.Sprintf("severity=%s, startsAt=%s", alert.Severity, alert.StartsAt.UTC().Format(time.RFC3339))
	if target := source.IncidentTarget(alert); target != "" {
		detail += "; объект: " + bounded(target, 192)
	}
	switch alert.Alertname {
	case "KubeHpaMaxedOut":
		detail += "; правило наблюдало HPA на верхнем пределе реплик не менее 15 минут"
	case "ChallengerProdTlsExpiringSoon":
		detail += "; правило сообщило, что до истечения сертификата менее 14 дней"
	}
	return detail
}

func bounded(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], string(utf8.RuneError))
}

func canReadAnalysis(access authorization.Access, record analysis.Record) bool {
	for _, scope := range record.Scopes {
		if !access.CanRead(model.Alert{Labels: map[string]string{"cluster": scope.Cluster, "namespace": scope.Namespace}}) {
			return false
		}
	}
	return true
}

func (s *Server) getAnalysis(w http.ResponseWriter, r *http.Request) {
	access, owner, ok := s.analysisAccess(w, r)
	if !ok {
		return
	}
	record, err := s.Analyses.store.Get(r.Context(), r.PathValue("id"), owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !canReadAnalysis(access, record)) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "analysis unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.canReadInvestigations(r.Context(), record, auth.SessionID(r.Context())) {
		http.NotFound(w, r)
		return
	}
	for i := range record.Investigations {
		record.Investigations[i].Checks = nil
		if record.Status == "interrupted" && record.Investigations[i].Status == "analyzing" {
			record.Investigations[i].Status = "interrupted"
			record.Investigations[i].Reason = "interrupted"
		}
	}
	hash := ""
	alertState := ""
	if record.Plan != nil {
		if record.Status == "ready" && time.Now().Before(record.Plan.ExpiresAt) &&
			s.canOfferFix(r, record) {
			hash = record.Plan.Hash(record.ID)
		}
		if record.Status != "ready" {
			alertState = fixAlertState(s.Hub.Snapshot(), record.Refs, record.Plan.Cluster)
		}
		if record.Status == "verifying" || record.Status == "unconfirmed" {
			s.refreshFix(r, &record)
		}
	}
	writeJSON(w, http.StatusOK, struct {
		ID             string                   `json:"id"`
		Status         string                   `json:"status"`
		Report         *analysis.Report         `json:"report,omitempty"`
		Evidence       []analysis.Evidence      `json:"evidence,omitempty"`
		Plan           *analysis.Plan           `json:"plan,omitempty"`
		PlanHash       string                   `json:"planHash,omitempty"`
		Alert          string                   `json:"alertState,omitempty"`
		FixAt          *time.Time               `json:"fixAt,omitempty"`
		Investigations []analysis.Investigation `json:"investigations,omitempty"`
	}{record.ID, record.Status, record.Report, record.Evidence, record.Plan, hash, alertState, approvalTime(record), record.Investigations})
}

func approvalTime(record analysis.Record) *time.Time {
	if record.FixAt.IsZero() {
		return nil
	}
	return &record.FixAt
}
