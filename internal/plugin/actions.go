package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/app"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

const (
	scopeItem      = "single_billboard"
	scopeSelection = "multi_billboard"
	scopeSpace     = "space"
)

type action struct {
	sp.ActionDescriptor
	run sp.ActionExecuteHandler
}

// actions lists what the right-click menu and sift's panel can do. The
// manifest declares the same actions. The viewer's menu offers those for one
// item or for empty space; the panel uses those for a selection.
func (p *Plugin) actions() []action {
	has := func(capability string) map[string]any {
		return map[string]any{"op": "has", "cap": capability}
	}
	return []action{
		{sp.ActionDescriptor{ID: "approve", Label: "Approve", Section: "sift", Scope: scopeItem, When: has(capQueued), Effects: []string{"toast"}}, p.approve},
		{sp.ActionDescriptor{ID: "reject", Label: "Reject", Section: "sift", Scope: scopeItem, When: has(capQueued), Effects: []string{"toast"}}, p.reject},
		{sp.ActionDescriptor{ID: "open_page", Label: "Open source page", Section: "sift", Scope: scopeItem, When: has(capHasPage), Effects: []string{"open_url"}}, p.openPage},
		{sp.ActionDescriptor{ID: "open_item", Label: "Open in sift", Section: "sift", Scope: scopeItem, When: has(capItem), Effects: []string{"open_url"}}, p.openItem},
		{sp.ActionDescriptor{ID: "approve_selected", Label: "Approve selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.approve},
		{sp.ActionDescriptor{ID: "reject_selected", Label: "Reject selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.reject},
		{sp.ActionDescriptor{ID: "open_web", Label: "Open sift", Section: "sift", Scope: scopeSpace, When: map[string]any{"op": "always"}, Effects: []string{"open_url"}}, p.openWeb},
	}
}

func (p *Plugin) approve(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.review(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		item, err := lib.Manager.ApproveItem(ctx, id, nil, false)
		if err != nil {
			return "", err
		}
		switch item.Status {
		case store.StatusApproved:
			return "approved", nil
		case store.StatusDownloading:
			return "downloading", nil
		default:
			// Another decision on the item is still running.
			return "", ingest.ErrDecided
		}
	})
}

func (p *Plugin) reject(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.review(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		return "rejected", lib.Manager.RejectQueued(ctx, id)
	})
}

// review decides on every queued item among keys and reports the outcome. It
// leaves others alone: rejecting an approved item would delete it, and that
// takes the web UI and its confirmation.
func (p *Plugin) review(ctx context.Context, keys []string, decide func(context.Context, *app.App, int64) (string, error)) (*sp.ActionExecuteResult, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return nil, err
	}
	var (
		outcomes = make(map[string]int)
		order    []string
		failure  error
	)
	count := func(outcome string) {
		if outcomes[outcome] == 0 {
			order = append(order, outcome)
		}
		outcomes[outcome]++
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		id, ok := itemID(key)
		if !ok {
			count("not in sift")
			continue
		}
		item, err := lib.Store.GetItem(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			count("already gone")
			continue
		}
		if err != nil {
			return nil, err
		}
		if item.Status != store.StatusPending && item.Status != store.StatusFailed {
			count("already decided")
			continue
		}
		// Stopping halfway would leave a moved file the database does not know.
		outcome, err := decide(context.WithoutCancel(ctx), lib, id)
		if errors.Is(err, ingest.ErrDecided) {
			outcome, err = "already decided", nil
		}
		if err != nil {
			p.logger.Warn("review item", "item", id, "err", err)
			failure = err
			outcome = "failed"
		}
		count(outcome)
	}
	parts := make([]string, len(order))
	for i, outcome := range order {
		parts[i] = fmt.Sprintf("%d %s", outcomes[outcome], outcome)
	}
	message := "sift: " + strings.Join(parts, ", ")
	if failure != nil {
		message += " (" + failure.Error() + ")"
	}
	return effect(sp.TypedEffect{Kind: "toast", Message: message, IsError: failure != nil}), nil
}

func (p *Plugin) openPage(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	item, err := p.item(ctx, in.ItemKeys)
	if err != nil {
		return nil, err
	}
	if !isWebPage(item.SourceURL) {
		return nil, errors.New("this item has no source page")
	}
	return effect(sp.TypedEffect{Kind: "open_url", URL: item.SourceURL}), nil
}

func (p *Plugin) openItem(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	item, err := p.item(ctx, in.ItemKeys)
	if err != nil {
		return nil, err
	}
	if item.Status == store.StatusApproved {
		return p.openURL(fmt.Sprintf("/library/%d", item.ID))
	}
	return p.openURL("/queue")
}

func (p *Plugin) openWeb(context.Context, *sp.Context, *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.openURL("/")
}

func (p *Plugin) openURL(path string) (*sp.ActionExecuteResult, error) {
	if err := p.webError(); err != nil {
		return nil, err
	}
	return effect(sp.TypedEffect{Kind: "open_url", URL: p.cfg.WebURL() + path}), nil
}

func (p *Plugin) item(ctx context.Context, keys []string) (store.Item, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return store.Item{}, err
	}
	if len(keys) != 1 {
		return store.Item{}, errors.New("choose one item")
	}
	id, ok := itemID(keys[0])
	if !ok {
		return store.Item{}, errors.New("not a sift item")
	}
	return lib.Store.GetItem(ctx, id)
}

func effect(e sp.TypedEffect) *sp.ActionExecuteResult {
	return &sp.ActionExecuteResult{Effects: []sp.TypedEffect{e}}
}
