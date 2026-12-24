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
		{sp.ActionDescriptor{ID: "restore", Label: "Restore to the library", Section: "sift", Scope: scopeItem, When: has(capRejected), Effects: []string{"toast"}}, p.restore},
		{sp.ActionDescriptor{ID: "forget", Label: "Let pulls find it again", Section: "sift", Scope: scopeItem, When: has(capRejected), Effects: []string{"toast"}}, p.forget},
		{sp.ActionDescriptor{ID: "open_page", Label: "Open source page", Section: "sift", Scope: scopeItem, When: has(capHasPage), Effects: []string{"open_url"}}, p.openPage},
		{sp.ActionDescriptor{ID: "open_item", Label: "Open in sift", Section: "sift", Scope: scopeItem, When: has(capItem), Effects: []string{"open_url"}}, p.openItem},
		{sp.ActionDescriptor{ID: "approve_selected", Label: "Approve selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.approve},
		{sp.ActionDescriptor{ID: "reject_selected", Label: "Reject selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.reject},
		{sp.ActionDescriptor{ID: "restore_selected", Label: "Restore selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.restore},
		{sp.ActionDescriptor{ID: "forget_selected", Label: "Let pulls find the selected again", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{"toast"}}, p.forget},
		{sp.ActionDescriptor{ID: "edit_selected", Label: "Edit selected", Section: "sift", Scope: scopeSelection, When: has(capItem), Effects: []string{}}, p.edit},
		{sp.ActionDescriptor{ID: "open_web", Label: "Open sift", Section: "sift", Scope: scopeSpace, When: map[string]any{"op": "always"}, Effects: []string{"open_url"}}, p.openWeb},
	}
}

func (p *Plugin) approve(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.review(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		item, err := lib.Manager.ApproveItem(ctx, id, nil, false)
		if err != nil {
			return "", err
		}
		return item.Status, nil // approved or downloading
	})
}

func (p *Plugin) reject(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.review(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		return "rejected", lib.Manager.RejectQueued(ctx, id)
	})
}

// review decides on every queued item among keys. It leaves others alone:
// rejecting an approved item would delete it, and that takes a confirmation.
func (p *Plugin) review(ctx context.Context, keys []string, decide func(context.Context, *app.App, int64) (string, error)) (*sp.ActionExecuteResult, error) {
	return p.each(ctx, keys, func(ctx context.Context, lib *app.App, key string) (string, error) {
		if _, ok := rejectedID(key); ok {
			return "already rejected", nil
		}
		id, ok := itemID(key)
		if !ok {
			return "not in sift", nil
		}
		item, err := lib.Store.GetItem(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return "already gone", nil
		}
		if err != nil {
			return "", err
		}
		if !item.Undecided() {
			return "already decided", nil
		}
		outcome, err := decide(ctx, lib, id)
		if errors.Is(err, ingest.ErrDecided) {
			return "already decided", nil
		}
		return outcome, err
	})
}

// restore downloads rejected items into the library.
func (p *Plugin) restore(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.unreject(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		item, err := lib.Manager.ApproveRejectedSource(ctx, id, nil, false)
		if err != nil {
			return "", err
		}
		return item.Status, nil // approved or downloading
	})
}

// forget takes items off the rejected list without getting them.
func (p *Plugin) forget(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	return p.unreject(ctx, in.ItemKeys, func(ctx context.Context, lib *app.App, id int64) (string, error) {
		return "off the rejected list. An older post needs a full rescan of its source", lib.Store.Unreject(ctx, id)
	})
}

func (p *Plugin) unreject(ctx context.Context, keys []string, do func(context.Context, *app.App, int64) (string, error)) (*sp.ActionExecuteResult, error) {
	return p.each(ctx, keys, func(ctx context.Context, lib *app.App, key string) (string, error) {
		id, ok := rejectedID(key)
		if !ok {
			return "not rejected", nil
		}
		outcome, err := do(ctx, lib, id)
		if errors.Is(err, store.ErrNotFound) {
			return "already restored", nil
		}
		return outcome, err
	})
}

// each works on the items one by one and reports how often each outcome came
// up. An item that fails does not stop the others.
func (p *Plugin) each(ctx context.Context, keys []string, do func(context.Context, *app.App, string) (outcome string, err error)) (*sp.ActionExecuteResult, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return nil, err
	}
	var (
		outcomes = make(map[string]int)
		order    []string
		failure  error
	)
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Stopping halfway would leave a moved file the database does not know.
		outcome, err := do(context.WithoutCancel(ctx), lib, key)
		if err != nil {
			p.logger.Warn("action on an item", "item", key, "err", err)
			failure, outcome = err, "failed"
		}
		if outcomes[outcome] == 0 {
			order = append(order, outcome)
		}
		outcomes[outcome]++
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
	page, _, err := p.pages(ctx, in.ItemKeys)
	if err != nil {
		return nil, err
	}
	if !isWebPage(page) {
		return nil, errors.New("this item has no source page")
	}
	return effect(sp.TypedEffect{Kind: "open_url", URL: page}), nil
}

func (p *Plugin) openItem(ctx context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	_, own, err := p.pages(ctx, in.ItemKeys)
	if err != nil {
		return nil, err
	}
	return p.openURL(own)
}

// pages returns an item's address on its site, and its page in sift.
func (p *Plugin) pages(ctx context.Context, keys []string) (site, own string, err error) {
	lib, err := p.library(ctx)
	if err != nil {
		return "", "", err
	}
	if len(keys) != 1 {
		return "", "", errors.New("choose one item")
	}
	if id, ok := rejectedID(keys[0]); ok {
		rej, err := lib.Store.GetRejectedSource(ctx, id)
		return rej.SourceURL, "/rejected", err
	}
	id, ok := itemID(keys[0])
	if !ok {
		return "", "", errors.New("not a sift item")
	}
	item, err := lib.Store.GetItem(ctx, id)
	if item.Status == store.StatusApproved {
		return item.SourceURL, fmt.Sprintf("/library/%d", id), err
	}
	return item.SourceURL, "/queue", err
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

func effect(e sp.TypedEffect) *sp.ActionExecuteResult {
	return &sp.ActionExecuteResult{Effects: []sp.TypedEffect{e}}
}
