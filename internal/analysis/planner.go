// Package analysis defines the contract between Alert Wall and the read-only planner.
package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Evidence struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

type Finding struct {
	EvidenceID string `json:"evidenceId"`
	Text       string `json:"text"`
}

type Report struct {
	Summary          string    `json:"summary"`
	Findings         []Finding `json:"findings"`
	Limitations      []string  `json:"limitations"`
	NextChecks       []string  `json:"nextChecks,omitempty"`
	RecommendRestart bool      `json:"recommendRestart"`
}

type Planner struct {
	URL   string
	Token string
}

var internalTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}()

func (p Planner) Analyze(ctx context.Context, evidence []Evidence) (Report, error) {
	var report Report
	body, err := json.Marshal(evidence)
	if err != nil {
		return report, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.URL, "/")+"/analyze", bytes.NewReader(body))
	if err != nil {
		return report, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.Token)
	client := &http.Client{Transport: internalTransport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return report, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return report, fmt.Errorf("planner status %d", res.StatusCode)
	}
	const limit = 32 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit {
		return report, errors.New("invalid planner response size")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return report, errors.New("invalid planner response")
	}
	if dec.Decode(new(any)) != io.EOF || strings.TrimSpace(report.Summary) == "" ||
		len(report.Summary) > 4000 || len(report.Findings) > 20 || len(report.Limitations) > 10 || len(report.NextChecks) > 5 {
		return report, errors.New("invalid planner report")
	}
	ids := make(map[string]bool, len(evidence))
	for _, item := range evidence {
		ids[item.ID] = true
	}
	for _, finding := range report.Findings {
		if !ids[finding.EvidenceID] {
			return report, errors.New("unknown evidence in planner report")
		}
		if strings.TrimSpace(finding.Text) == "" || len(finding.Text) > 2000 {
			return report, errors.New("invalid finding")
		}
	}
	for _, item := range report.Limitations {
		if len(item) > 1000 {
			return report, errors.New("invalid limitation")
		}
	}
	for _, item := range report.NextChecks {
		if strings.TrimSpace(item) == "" || len(item) > 1000 {
			return report, errors.New("invalid next check")
		}
	}
	if len(report.Findings) == 0 {
		report.RecommendRestart = false
	}
	return report, nil
}
