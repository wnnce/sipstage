// Package api defines the bodies of the REST API. They are its public
// contract: handlers return these types only, never internal ones, and an
// OpenAPI document can be generated from them later.
package api

import (
	"encoding/json"
	"time"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Error is the body of every non-2xx response.
type Error struct {
	// Code is a sipstage error code, e.g. "not_found".
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Number is a live reservation of the caller.
type Number struct {
	Number    string            `json:"number"`
	SessionID string            `json:"session_id"`
	ExpiresAt time.Time         `json:"expires_at"`
	MaxCalls  int               `json:"max_calls,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// NumberList is the body of GET /v1/numbers.
type NumberList struct {
	Numbers []Number `json:"numbers"`
}

// Call summarises one call, live or ended.
type Call struct {
	ID         string            `json:"id"`
	SessionID  string            `json:"session_id"`
	Info       sipstage.CallInfo `json:"info"`
	StartedAt  time.Time         `json:"started_at"`
	AnsweredAt time.Time         `json:"answered_at,omitzero"`
	EndedAt    time.Time         `json:"ended_at,omitzero"`
	Codec      string            `json:"codec,omitempty"`
	// Cause and Code are set once the call has ended (see call.ended).
	Cause    string            `json:"cause,omitempty"`
	Code     int               `json:"code,omitempty"`
	Duration time.Duration     `json:"duration_ns"`
	Stats    sipstage.RTPStats `json:"stats"`
	// EventsDropped counts events beyond the per-call history limit.
	EventsDropped int `json:"events_dropped,omitempty"`
}

// CallList is the body of GET /v1/calls, newest first.
type CallList struct {
	Calls []Call `json:"calls"`
}

// EventList is the body of GET /v1/calls/{id}/events. Each event is the
// same JSON object as on the WebSocket, with its "type".
type EventList struct {
	Events []json.RawMessage `json:"events"`
}

// Asset is uploaded audio for media.play.
type Asset struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Duration  time.Duration `json:"duration_ns"`
	CreatedAt time.Time     `json:"created_at"`
}

// AssetList is the body of GET /v1/assets.
type AssetList struct {
	Assets []Asset `json:"assets"`
}

// Recording describes a call recording; GET /v1/recordings/{id} returns the WAV.
type Recording struct {
	ID        string        `json:"id"`
	CallID    string        `json:"call_id"`
	CreatedAt time.Time     `json:"created_at"`
	ExpiresAt time.Time     `json:"expires_at"`
	Duration  time.Duration `json:"duration_ns"`
	Ready     bool          `json:"ready"`
}

// RetainRecording is the body of POST /v1/recordings/{id}/retain.
type RetainRecording struct {
	// Retention is a Go duration such as "48h", counted from now.
	Retention string `json:"retention"`
}

// Status is the body of /healthz and /readyz.
type Status struct {
	Status string `json:"status"`
}

// Health and readiness statuses.
const (
	StatusOK       = "ok"
	StatusReady    = "ready"
	StatusStarting = "starting"
)

// Version is the body of /version.
type Version struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
	GoVersion string `json:"go_version"`
}
