package plugin

import (
	"context"
	"encoding/json"
	"net/http"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"
)

type httpBody struct {
	Format string `json:"format"`
	Value  any    `json:"value"`
}

type httpResult struct {
	Status int      `json:"status"`
	Body   httpBody `json:"body"`
}

// handleHTTP answers the route the manifest declares, for sift's panel.
func (p *Plugin) handleHTTP(ctx context.Context, _ *sp.Context, raw json.RawMessage, _ *sp.MessageAttachments) (any, error) {
	var in struct {
		Method string `json:"method"`
		Path   string `json:"path"`
		Body   struct {
			Value json.RawMessage `json:"value"`
		} `json:"body"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, sp.NewRPCError(sp.CodeInvalidParams, err.Error())
	}
	if in.Method != http.MethodPost || in.Path != "/sift/panel" {
		return failure(http.StatusNotFound, "no such route"), nil
	}
	var request panelRequest
	if err := json.Unmarshal(in.Body.Value, &request); err != nil {
		return failure(http.StatusBadRequest, err.Error()), nil
	}
	lib, err := p.library(ctx)
	if err != nil {
		return failure(http.StatusServiceUnavailable, err.Error()), nil
	}
	p.mu.Lock()
	editing := p.editing
	p.mu.Unlock()
	view, err := (&panel{lib: lib, cfg: p.cfg, scene: p.scene, editing: editing}).answer(ctx, request)
	if err != nil {
		return failure(http.StatusInternalServerError, err.Error()), nil
	}
	return reply(http.StatusOK, view), nil
}

func reply(status int, value any) httpResult {
	return httpResult{Status: status, Body: httpBody{Format: "json", Value: value}}
}

func failure(status int, message string) httpResult {
	return reply(status, map[string]string{"error": message})
}
