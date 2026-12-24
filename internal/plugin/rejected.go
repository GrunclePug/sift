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

// withCopies ends the name of a page that also has the rejected copies of what
// is in the library.
const withCopies = "copies"

// rejectedPage lists what kinds of rejected items there are.
func (p *panel) rejectedPage(ctx context.Context, copies string) ([]widget, error) {
	chunks, err := p.lib.Store.RejectedChunks(ctx, "", copies != withCopies)
	if err != nil {
		return nil, err
	}
	other := open("Show copies of duplicates too", pageRejected+"/"+withCopies)
	if copies == withCopies {
		other = open("Hide copies of duplicates", pageRejected)
	}
	if len(chunks) == 0 {
		return []widget{text("Nothing is rejected."), other}, nil
	}
	page := []widget{text("Choose what to look at. sift gets the pictures from their sites, and deletes them again when you close the viewer.")}
	for _, chunk := range chunks {
		page = append(page, row(
			open(views.ChunkLabel(chunk.Platform, chunk.MediaType), rejectedKind(0, chunk.Platform, chunk.MediaType, copies)),
			text(fmt.Sprint(chunk.Count)),
		))
	}
	return append(page, other), nil
}

// rejectedKind names the page with a part of the rejected items of one kind.
func rejectedKind(part int, platform, mediaType, copies string) string {
	name := fmt.Sprintf("%s/%d/%s/%s", pageRejectedKind, part, platform, mediaType)
	if copies == withCopies {
		name += "/" + withCopies
	}
	return name
}

// rejectedKindPage puts rejected items of one kind in the scene.
func (p *panel) rejectedKindPage(ctx context.Context, at int, platform, mediaType, copies string) ([]widget, error) {
	filter := store.RejectedFilter{Platform: platform, MediaType: mediaType, HideAutoDupes: copies != withCopies, Limit: shownRejected}
	filter.Offset = max(at, 0) * shownRejected
	rejected, total, err := p.lib.Store.ListRejectedFiltered(ctx, filter)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return nil, store.ErrNotFound
	}
	if last := (total - 1) / shownRejected; at > last { // some were restored
		return p.rejectedKindPage(ctx, last, platform, mediaType, copies)
	}
	for _, rej := range rejected {
		p.front = append(p.front, ref{rejected: rej.ID})
	}
	above := pageRejected
	if copies == withCopies {
		above += "/" + withCopies
	}
	page := []widget{
		heading(above, views.ChunkLabel(platform, mediaType)),
		text(plural(total, "rejected item")),
		look(len(p.front)),
	}
	name := func(at int) string { return rejectedKind(at, platform, mediaType, copies) }
	p.at = name(at)
	page = append(page, pager(name, at, shownRejected, total)...)
	page = append(page, widget{
		Kind: "selection", Text: "Select items to restore them.",
		Items: []widget{onSelection("Restore", "restore_selected"), onSelection("Let pulls find them", "forget_selected")},
	})
	p.scene.show(p.lib, p.front)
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
