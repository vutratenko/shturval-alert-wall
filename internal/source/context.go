package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

const (
	contextBefore = 15 * time.Minute
	contextAfter  = 5 * time.Minute
	contextStep   = time.Minute
)

type ContextSample struct {
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

type Context struct {
	Available bool            `json:"available"`
	Samples   []ContextSample `json:"samples,omitempty"`
	Error     string          `json:"error,omitempty"`
}

type namedQuery struct {
	Name      string
	Query     string
	Recent    bool
	Timestamp bool
}

// IncidentTarget exposes only the identity needed to interpret supported alerts.
func IncidentTarget(alert model.Alert) string {
	switch alert.Alertname {
	case "KubeHpaMaxedOut":
		ns, name := alert.Labels["namespace"], alert.Labels["horizontalpodautoscaler"]
		if ns != "" && name != "" {
			return ns + "/" + name
		}
	case "ChallengerProdTlsExpiringSoon":
		u, err := url.Parse(alert.Labels["instance"])
		if err == nil && u.Scheme == "https" && u.User == nil {
			return u.Hostname()
		}
	}
	return ""
}

// ContextQueries returns the fixed metric queries for an alert. Label values are quoted.
// A cluster matcher is added only when the alert itself carries a cluster label.
func ContextQueries(alert model.Alert) []namedQuery {
	switch alert.Alertname {
	case "KubeHpaMaxedOut":
		if IncidentTarget(alert) == "" || alert.Labels["cluster"] == "" {
			return nil
		}
		match := selector(alert, "namespace", alert.Labels["namespace"], "horizontalpodautoscaler", alert.Labels["horizontalpodautoscaler"])
		return []namedQuery{
			{Name: "Реплики HPA, текущие", Query: "max(kube_horizontalpodautoscaler_status_current_replicas{" + match + "})", Recent: true},
			{Name: "Реплики HPA, желаемые", Query: "max(kube_horizontalpodautoscaler_status_desired_replicas{" + match + "})", Recent: true},
			{Name: "Реплики HPA, лимит", Query: "max(kube_horizontalpodautoscaler_spec_max_replicas{" + match + "})", Recent: true},
		}
	case "ChallengerProdTlsExpiringSoon":
		if IncidentTarget(alert) == "" || alert.Labels["cluster"] == "" || alert.Labels["job"] != "challenger-prod-endpoints" {
			return nil
		}
		match := selector(alert, "job", "challenger-prod-endpoints", "instance", alert.Labels["instance"])
		return []namedQuery{{Name: "Срок действия TLS-сертификата (UTC)", Query: "min(probe_ssl_earliest_cert_expiry{" + match + "} > 0)", Recent: true, Timestamp: true}}
	}
	var out []namedQuery
	node := strings.TrimSpace(alert.Labels["node"])
	if node != "" {
		out = append(out, namedQuery{
			Name:  "нода Ready",
			Query: "kube_node_status_condition{" + selector(alert, "node", node, "condition", "Ready", "status", "true") + "}",
		})
	}
	ns := strings.TrimSpace(alert.Namespace)
	if ns == "" {
		ns = strings.TrimSpace(alert.Labels["namespace"])
	}
	pod := strings.TrimSpace(alert.Labels["pod"])
	if ns != "" && pod != "" {
		out = append(out, namedQuery{
			Name:  "рестарты пода",
			Query: "sum(kube_pod_container_status_restarts_total{" + selector(alert, "namespace", ns, "pod", pod) + "})",
		})
	}
	return out
}

func selector(alert model.Alert, pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2+1)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, pairs[i]+"="+promQuote(pairs[i+1]))
	}
	if cluster := strings.TrimSpace(alert.Labels["cluster"]); cluster != "" {
		parts = append(parts, "cluster="+promQuote(cluster))
	}
	return strings.Join(parts, ",")
}

func promQuote(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// QueryContext loads the first and last sample of each fixed query. An empty query list
// does not call VictoriaMetrics.
func QueryContext(ctx context.Context, selectURL string, client *http.Client, alert model.Alert, now time.Time) (Context, error) {
	return queryContext(ctx, selectURL, client, alert, now)
}

func QueryScopedContext(ctx context.Context, selectURL string, client *http.Client, alert model.Alert, now time.Time, includeNode bool) (Context, error) {
	if cluster := alert.Labels["cluster"]; cluster == "" || cluster == "unknown" {
		return Context{Available: false}, nil
	}
	alert.Labels = copyStringMap(alert.Labels)
	alert.Namespace = alert.Labels["namespace"]
	if !includeNode {
		delete(alert.Labels, "node")
		if alert.Alertname == "ChallengerProdTlsExpiringSoon" {
			return Context{Available: false}, nil
		}
	}
	return queryContext(ctx, selectURL, client, alert, now)
}

func queryContext(ctx context.Context, selectURL string, client *http.Client, alert model.Alert, now time.Time) (Context, error) {
	queries := ContextQueries(alert)
	if len(queries) == 0 {
		return Context{Available: true}, nil
	}
	if client == nil {
		client = http.DefaultClient
	}
	samples := make([]ContextSample, 0, len(queries))
	var queryErr error
	for _, query := range queries {
		start, end := contextWindow(alert.StartsAt, now)
		if query.Recent {
			start, end = now.Add(-contextBefore), now
		}
		points, err := queryRange(ctx, client, selectURL, query.Query, start, end)
		if err != nil {
			queryErr = errors.Join(queryErr, err)
			continue
		}
		if len(points) == 0 {
			continue
		}
		format := formatSample
		if query.Timestamp {
			format = func(value float64) string { return time.Unix(int64(value), 0).UTC().Format(time.RFC3339) }
		}
		sample := ContextSample{Name: query.Name, After: format(points[len(points)-1])}
		if len(points) > 1 {
			sample.Before = format(points[0])
		}
		samples = append(samples, sample)
	}
	return Context{Available: true, Samples: samples}, queryErr
}

func contextWindow(starts, now time.Time) (time.Time, time.Time) {
	if starts.IsZero() {
		return now.Add(-contextBefore), now
	}
	start := starts.Add(-contextBefore)
	end := starts.Add(contextAfter)
	if end.After(now) {
		end = now
	}
	if !end.After(start) {
		end = start.Add(contextStep)
	}
	return start, end
}

func queryRange(ctx context.Context, client *http.Client, selectURL, query string, start, end time.Time) ([]float64, error) {
	u, err := url.Parse(strings.TrimRight(selectURL, "/"))
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query_range"
	q := u.Query()
	q.Set("query", query)
	q.Set("start", strconv.FormatInt(start.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	q.Set("step", strconv.FormatInt(int64(contextStep.Seconds()), 10))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vmselect: %s", resp.Status)
	}
	var raw struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Values [][]any `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	if raw.Status != "success" {
		return nil, fmt.Errorf("vmselect: status %s", raw.Status)
	}
	if len(raw.Data.Result) == 0 || len(raw.Data.Result[0].Values) == 0 {
		return nil, nil
	}
	points := make([]float64, 0, len(raw.Data.Result[0].Values))
	for _, pair := range raw.Data.Result[0].Values {
		if len(pair) < 2 {
			continue
		}
		text, ok := pair[1].(string)
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(text, 64)
		if err != nil {
			continue
		}
		points = append(points, value)
	}
	return points, nil
}

func formatSample(value float64) string {
	if value == 0 || value == 1 || value == -1 {
		return strconv.FormatInt(int64(value), 10)
	}
	rounded := math.Round(value*10) / 10
	return strconv.FormatFloat(rounded, 'f', 1, 64)
}
