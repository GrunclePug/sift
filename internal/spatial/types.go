// Package spatial implements the Mixed-Media-Spatial-Renderer HTTP API contract
// (GET /health, POST /catalog/stream, POST /projection, POST /viewport).
package spatial

import "encoding/json"

// Wire capability names matching poipoi300/Mixed-Media-Spatial-Renderer.
const (
	CapSessionViewport = "session_viewport"
	CapRootless        = "rootless"
	CapPointKeys       = "point_keys"
	CapDeltaStream     = "delta_stream"
)

// HealthResponse is returned by GET /health.
type HealthResponse struct {
	Status       string   `json:"status"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// ProjectionRequest is the shared request body for POST /catalog/stream and POST /projection.
type ProjectionRequest struct {
	Roots              []string          `json:"roots"`
	URLCatalogs        []json.RawMessage `json:"url_catalogs,omitempty"`
	ControlValues      map[string]any    `json:"control_values"`
	Activated          *string           `json:"activated"`
	Offset             int               `json:"offset"`
	Limit              int               `json:"limit"`
	ClientCapabilities []string          `json:"client_capabilities,omitempty"`
	SessionID          string            `json:"session_id,omitempty"`
	StreamEpoch        uint64            `json:"stream_epoch,omitempty"`
}

// ViewportRequest is sent by session-capable viewers to POST /viewport.
type ViewportRequest struct {
	SessionID            string     `json:"session_id"`
	StreamEpoch          uint64     `json:"stream_epoch"`
	CoordRevision        uint64     `json:"coord_revision"`
	PositionCube         [3]float32 `json:"position_cube"`
	Forward              [3]float32 `json:"forward"`
	Speed                float32    `json:"speed"`
	Active               bool       `json:"active"`
	RequestAroundCamera  bool       `json:"request_around_camera"`
	NearestPointKey      *string    `json:"nearest_point_key,omitempty"`
	YieldAckSeq          uint64     `json:"yield_ack_seq"`
	Yielded              bool       `json:"yielded"`
	EffectiveBudgetBytes uint64     `json:"effective_budget_bytes"`
}

// ControlOption is one choice inside a Select widget.
type ControlOption struct {
	Value  string  `json:"value"`
	Label  string  `json:"label"`
	Detail *string `json:"detail,omitempty"`
}

// StatLine is a read-only status line displayed at the top of the panel pill.
type StatLine struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// ControlWidget matches spatial_api::ControlWidget's internally tagged enum.
type ControlWidget struct {
	Kind        string          `json:"kind"`
	ID          string          `json:"id"`
	Label       string          `json:"label"`
	Detail      *string         `json:"detail,omitempty"`
	Collapsible bool            `json:"collapsible,omitempty"`
	Children    []ControlWidget `json:"children,omitempty"`
	Value       any             `json:"value,omitempty"`
	Options     []ControlOption `json:"options,omitempty"`
	Minimum     *float64        `json:"minimum,omitempty"`
	Maximum     *float64        `json:"maximum,omitempty"`
	Step        *float64        `json:"step,omitempty"`
	Disabled    bool            `json:"disabled,omitempty"`
	Submits     *bool           `json:"submits,omitempty"`
}

// ControlPanel describes the server-driven UI rendered by the viewer.
type ControlPanel struct {
	Revision uint64          `json:"revision"`
	Title    string          `json:"title,omitempty"`
	Summary  string          `json:"summary,omitempty"`
	Stats    []StatLine      `json:"stats"`
	Error    *string         `json:"error"`
	Widgets  []ControlWidget `json:"widgets"`
}

// PointGroup lets the viewer collapse points into 3D folders.
type PointGroup struct {
	Key    string     `json:"key"`
	Index  [3]uint32  `json:"index"`
	Offset [3]float32 `json:"offset"`
}

// ProjectionPoint matches spatial_api::ProjectionPoint.
type ProjectionPoint struct {
	ImageID          uint64      `json:"image_id"`
	PointKey         string      `json:"point_key,omitempty"`
	Path             string      `json:"path"`
	Position         [3]float32  `json:"position"`
	Group            *PointGroup `json:"group,omitempty"`
	Width            *uint32     `json:"width"`
	Height           *uint32     `json:"height"`
	MediaType        string      `json:"media_type"`
	DurationSeconds  *float32    `json:"duration_seconds"`
	CoordinateLabels [3]*string  `json:"coordinate_labels"`
}

// ProjectionPage matches spatial_api::ProjectionPage.
type ProjectionPage struct {
	AxisLabels [3]*string        `json:"axis_labels"`
	ScoreLabel *string           `json:"score_label,omitempty"`
	Offset     int               `json:"offset"`
	Limit      int               `json:"limit"`
	Total      int               `json:"total"`
	Points     []ProjectionPoint `json:"points"`
}

// CatalogSnapshot is returned by POST /projection.
type CatalogSnapshot struct {
	Panel      ControlPanel   `json:"panel"`
	Projection ProjectionPage `json:"projection"`
}

// SnapshotEvent is emitted on POST /catalog/stream as kind="snapshot".
type SnapshotEvent struct {
	Kind          string         `json:"kind"`
	Complete      bool           `json:"complete"`
	Roots         []string       `json:"roots"`
	SessionID     string         `json:"session_id,omitempty"`
	StreamEpoch   uint64         `json:"stream_epoch,omitempty"`
	CoordRevision uint64         `json:"coord_revision,omitempty"`
	Panel         ControlPanel   `json:"panel"`
	Projection    ProjectionPage `json:"projection"`
}

// HeartbeatEvent keeps a long-lived catalog stream alive past the 30s client read timeout.
type HeartbeatEvent struct {
	Kind string `json:"kind"`
}

// SessionExpiredEvent ends a stream when a session ID is no longer valid.
type SessionExpiredEvent struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// ErrorEvent terminates a finite stream with an error message.
type ErrorEvent struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}
