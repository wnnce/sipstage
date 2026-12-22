package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wnnce/sipstage/pkg/api"
)

// AdminClient talks to sipd's private operational endpoints (/healthz,
// /readyz, /version, /metrics).
type AdminClient struct {
	base string
	http *http.Client
}

// NewAdmin returns a client for sipd's admin base URL (e.g. "http://127.0.0.1:9090").
// If hc is nil, a fresh *http.Client is used.
func NewAdmin(baseURL string, hc *http.Client) *AdminClient {
	if hc == nil {
		hc = &http.Client{}
	}
	return &AdminClient{base: strings.TrimRight(strings.TrimSpace(baseURL), "/"), http: hc}
}

// Health calls GET /healthz.
func (a *AdminClient) Health(ctx context.Context) (api.Status, error) {
	var out api.Status
	if err := a.getJSON(ctx, "/healthz", &out); err != nil {
		return api.Status{}, err
	}
	return out, nil
}

// Ready calls GET /readyz. It returns the decoded status even when the
// server replies 503 Starting, alongside a non-nil error if not ready.
func (a *AdminClient) Ready(ctx context.Context) (api.Status, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/readyz", nil)
	if err != nil {
		return api.Status{}, fmt.Errorf("client: build GET /readyz: %w", err)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return api.Status{}, fmt.Errorf("client: GET /readyz: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out api.Status
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return api.Status{}, fmt.Errorf("client: decode GET /readyz (status %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("client: GET /readyz: status %d (%s)", resp.StatusCode, out.Status)
	}
	return out, nil
}

// Version calls GET /version.
func (a *AdminClient) Version(ctx context.Context) (api.Version, error) {
	var out api.Version
	if err := a.getJSON(ctx, "/version", &out); err != nil {
		return api.Version{}, err
	}
	return out, nil
}

// Metrics calls GET /metrics and returns the Prometheus text exposition body.
func (a *AdminClient) Metrics(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/metrics", nil)
	if err != nil {
		return "", fmt.Errorf("client: build GET /metrics: %w", err)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("client: GET /metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", decodeHTTPError(http.MethodGet, "/metrics", resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("client: read GET /metrics: %w", err)
	}
	return string(raw), nil
}

func (a *AdminClient) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return fmt.Errorf("client: build GET %s: %w", path, err)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("client: GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return decodeHTTPError(http.MethodGet, path, resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("client: decode GET %s: %w", path, err)
	}
	return nil
}
