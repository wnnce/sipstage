package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/protocol"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// maxErrorBody bounds how much of a non-2xx error body is read.
const maxErrorBody = 16 << 10

// ListCallsOptions filters calls returned by Client.ListCalls.
type ListCallsOptions struct {
	// Number restricts results to calls involving this number.
	Number string
	// Limit bounds the maximum number of calls returned (0 means server default).
	Limit int
}

// ListNumbers returns the numbers currently reserved by the authenticated owner
// (GET /v1/numbers).
func (c *Client) ListNumbers(ctx context.Context) ([]api.Number, error) {
	var out api.NumberList
	if err := c.doJSON(ctx, http.MethodGet, "/v1/numbers", nil, &out); err != nil {
		return nil, err
	}
	return out.Numbers, nil
}

// ListCalls returns call history for the authenticated owner, newest first
// (GET /v1/calls).
func (c *Client) ListCalls(ctx context.Context, opts ListCallsOptions) ([]api.Call, error) {
	q := url.Values{}
	if opts.Number != "" {
		q.Set("number", opts.Number)
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	path := "/v1/calls"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out api.CallList
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Calls, nil
}

// GetCall returns the summary of one call (GET /v1/calls/{id}).
func (c *Client) GetCall(ctx context.Context, id string) (api.Call, error) {
	if id == "" {
		return api.Call{}, fmt.Errorf("client: call id is required: %w", sipstage.ErrInvalidArgument)
	}
	var out api.Call
	if err := c.doJSON(ctx, http.MethodGet, "/v1/calls/"+url.PathEscape(id), nil, &out); err != nil {
		return api.Call{}, err
	}
	return out, nil
}

// CallEvents returns the decoded event log of one call (GET /v1/calls/{id}/events).
func (c *Client) CallEvents(ctx context.Context, id string) ([]sipstage.Event, error) {
	if id == "" {
		return nil, fmt.Errorf("client: call id is required: %w", sipstage.ErrInvalidArgument)
	}
	var out api.EventList
	if err := c.doJSON(ctx, http.MethodGet, "/v1/calls/"+url.PathEscape(id)+"/events", nil, &out); err != nil {
		return nil, err
	}
	events := make([]sipstage.Event, 0, len(out.Events))
	for i, raw := range out.Events {
		ev, err := protocol.UnmarshalEventJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("client: decode call %s event %d: %w", id, i, err)
		}
		events = append(events, ev)
	}
	return events, nil
}

// UploadAsset uploads a mono 8 or 16 kHz PCM16 WAV for media.play
// (POST /v1/assets?name=...).
func (c *Client) UploadAsset(ctx context.Context, name string, wav io.Reader) (api.Asset, error) {
	if wav == nil {
		return api.Asset{}, fmt.Errorf("client: asset wav reader is required: %w", sipstage.ErrInvalidArgument)
	}
	path := "/v1/assets"
	if name != "" {
		path += "?name=" + url.QueryEscape(name)
	}
	resp, err := c.doRequest(ctx, http.MethodPost, path, "audio/wav", wav)
	if err != nil {
		return api.Asset{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out api.Asset
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return api.Asset{}, fmt.Errorf("client: decode asset response: %w", err)
	}
	return out, nil
}

// ListAssets returns all uploaded audio assets of the authenticated owner
// (GET /v1/assets).
func (c *Client) ListAssets(ctx context.Context) ([]api.Asset, error) {
	var out api.AssetList
	if err := c.doJSON(ctx, http.MethodGet, "/v1/assets", nil, &out); err != nil {
		return nil, err
	}
	return out.Assets, nil
}

// DeleteAsset deletes an uploaded audio asset (DELETE /v1/assets/{id}).
func (c *Client) DeleteAsset(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("client: asset id is required: %w", sipstage.ErrInvalidArgument)
	}
	return c.doJSON(ctx, http.MethodDelete, "/v1/assets/"+url.PathEscape(id), nil, nil)
}

// DownloadRecording opens the WAV stream of a finished call recording
// (GET /v1/recordings/{id}). The caller must close the returned ReadCloser.
func (c *Client) DownloadRecording(ctx context.Context, id string) (io.ReadCloser, error) {
	if id == "" {
		return nil, fmt.Errorf("client: recording id is required: %w", sipstage.ErrInvalidArgument)
	}
	resp, err := c.doRequest(ctx, http.MethodGet, "/v1/recordings/"+url.PathEscape(id), "", nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// RetainRecording extends the retention of a recording counted from now
// (POST /v1/recordings/{id}/retain).
func (c *Client) RetainRecording(ctx context.Context, id string, retention time.Duration) (api.Recording, error) {
	if id == "" {
		return api.Recording{}, fmt.Errorf("client: recording id is required: %w", sipstage.ErrInvalidArgument)
	}
	if retention <= 0 {
		return api.Recording{}, fmt.Errorf("client: retention must be positive: %w", sipstage.ErrInvalidArgument)
	}
	var out api.Recording
	body := api.RetainRecording{Retention: retention.String()}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/recordings/"+url.PathEscape(id)+"/retain", body, &out); err != nil {
		return api.Recording{}, err
	}
	return out, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, dst any) error {
	var body io.Reader
	var contentType string
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("client: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	resp, err := c.doRequest(ctx, method, path, contentType, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if dst == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("client: decode %s %s: %w", method, path, err)
	}
	return nil
}

func (c *Client) doRequest(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.httpBase+path, body)
	if err != nil {
		return nil, fmt.Errorf("client: build %s %s: %w", method, path, err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client: %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, decodeHTTPError(method, path, resp)
}

func decodeHTTPError(method, path string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var apiErr api.Error
	if json.Unmarshal(raw, &apiErr) == nil && apiErr.Code != "" {
		msg := apiErr.Message
		if msg == "" {
			msg = apiErr.Code
		}
		return fmt.Errorf("client: %s %s: %w", method, path, &sipstage.Error{Code: apiErr.Code, Message: msg})
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("client: %s %s: %w", method, path, sipstage.ErrUnauthorized)
	case http.StatusNotFound:
		return fmt.Errorf("client: %s %s: %w", method, path, sipstage.ErrNotFound)
	}
	snippet := strings.TrimSpace(string(raw))
	if snippet != "" {
		return fmt.Errorf("client: %s %s: status %d: %s", method, path, resp.StatusCode, snippet)
	}
	return fmt.Errorf("client: %s %s: status %d", method, path, resp.StatusCode)
}
