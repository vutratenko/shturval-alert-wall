package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

type Investigation struct {
	Cluster   string              `json:"cluster,omitempty"`
	Namespace string              `json:"namespace"`
	Status    string              `json:"status"`
	Reason    string              `json:"reason,omitempty"`
	Text      string              `json:"text,omitempty"`
	Evidence  []Evidence          `json:"evidence,omitempty"`
	Steps     []InvestigationStep `json:"steps,omitempty"`
	Checks    []PermissionCheck   `json:"checks,omitempty"`
}

type InvestigationStep struct {
	Tool   Tool   `json:"tool"`
	Status string `json:"status"`
}

type StepResult struct {
	ID     string `json:"id"`
	Tool   *Tool  `json:"tool,omitempty"`
	Text   string `json:"text,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type Exchange struct {
	ID     string `json:"id"`
	Tool   Tool   `json:"tool"`
	Result string `json:"result"`
}

type StepRequest struct {
	Namespace string     `json:"namespace"`
	Evidence  []Evidence `json:"evidence"`
	History   []Exchange `json:"history"`
	Final     bool       `json:"final"`
}

func (p Planner) Step(ctx context.Context, req StepRequest) (StepResult, error) {
	var out StepResult
	err := postInternal(ctx, strings.TrimRight(p.URL, "/")+"/step", p.Token, req, &out, 20*time.Second)
	return out, err
}

func postInternal(ctx context.Context, url, token string, input, output any, timeout time.Duration) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: internalTransport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusForbidden {
		return ErrReadDenied
	}
	if output == nil && res.StatusCode == http.StatusNoContent {
		return nil
	}
	if res.StatusCode != http.StatusOK || output == nil {
		return errors.New("internal investigation service unavailable")
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(output); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid investigation response")
	}
	return nil
}
