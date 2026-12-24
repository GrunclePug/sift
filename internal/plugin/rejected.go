package plugin

import (
	"context"
	"fmt"

	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

// shownRejected is how many rejected items stand in the scene at a time. Each
// needs a request to its site for a picture.
const shownRejected = 24

// rejectedPage lists what kinds of rejected items there are.
func (p *panel) rejectedPage(ctx context.Context) ([]widget, error) {
	chunks, err := p.lib.Store.RejectedChunks(ctx, "", true)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return []widget{text("Nothing is rejected.")}, nil
	}
	page := []widget{text("Choose what to look at. sift gets the pictures from their sites, and deletes them again when you close the viewer.")}
	for _, chunk := range chunks {
		page = append(page, row(
			open(views.ChunkLabel(chunk.Platform, chunk.MediaType), pageRejectedKind+"/0/"+chunk.Platform+"/"+chunk.MediaType),
			text(fmt.Sprint(chunk.Count)),
		))
	}
	return append(page, text("Exact copies of what you have are not listed.")), nil
}

// rejectedKindPage puts rejected items of one kind in the scene.
func (p *panel) rejectedKindPage(ctx context.Context, at int, platform, mediaType string) ([]widget, error) {
	filter := store.RejectedFilter{Platform: platform, MediaType: mediaType, HideAutoDupes: true, Limit: shownRejected}
	filter.Offset = max(at, 0) * shownRejected
	rejected, total, err := p.lib.Store.ListRejectedFiltered(ctx, filter)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return nil, store.ErrNotFound
	}
	if last := (total - 1) / shownRejected; at > last { // some were restored
		return p.rejectedKindPage(ctx, last, platform, mediaType)
	}
	for _, rej := range rejected {
		p.front = append(p.front, ref{rejected: rej.ID})
	}
	page := []widget{
		heading(pageRejected, views.ChunkLabel(platform, mediaType)),
		text(plural(total, "rejected item")),
		p.scene.look(),
	}
	name := func(at int) string { return fmt.Sprintf("%s/%d/%s/%s", pageRejectedKind, at, platform, mediaType) }
	p.at = name(at)
	page = append(page, pager(name, at, shownRejected, total)...)
	page = append(page, widget{
		Kind: "selection", Text: "Select items to restore them.",
		Items: []widget{onSelection("Restore", "restore_selected"), onSelection("Let pulls find them", "forget_selected")},
	})
	loading, without := p.scene.pictures(p.front)
	if loading > 0 {
		p.busy = true
		page = append(page, text("Getting "+plural(loading, "picture")))
	}
	if without > 0 {
		page = append(page, text(plural(without, "item")+" without a picture"))
	}
	return page, nil
}
