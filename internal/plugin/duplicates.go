package plugin

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

// duplicatesPage shows the pair with this ID, or the first one that waits for
// a decision. The page keeps its pair, so that a refresh does not put another
// one under the buttons.
func (p *panel) duplicatesPage(ctx context.Context, id int64) ([]widget, error) {
	open, err := p.lib.Store.OpenPairs(ctx)
	if err != nil {
		return nil, err
	}
	scan := []widget{
		divider(),
		toggle("similar", "Also what only looks similar", false),
		button("Look for duplicates", "scan-duplicates"),
	}
	if len(open) == 0 {
		return append([]widget{text("No duplicates wait for a decision.")}, scan...), nil
	}
	at := max(slices.Index(open, id), 0)
	id = open[at]
	p.at = join(pageDuplicates, id)
	pair, err := p.lib.Store.GetDuplicatePair(ctx, id)
	if err != nil {
		return nil, err
	}

	page := []widget{
		row(openPair("<", open, at-1), widget{Kind: "title", Text: strconv.Itoa(at+1) + " of " + strconv.Itoa(len(open))}, openPair(">", open, at+1)),
		text(pair.Reason + "."),
		p.scene.look(),
		// The decision counts for the pair as it is shown here.
		{Kind: "hidden", Name: "seen", Value: pair.State()},
	}
	if pair.LeftItem != nil {
		p.front = append(p.front, ref{item: pair.LeftItem.ID})
		page = append(page, copyInfo("Left", pair.LeftItem, pair.RightItem)...)
	}
	do := func(text, action string) widget { return button(text, action+"/"+strconv.FormatInt(id, 10)) }
	var decide []widget
	switch {
	case pair.RightItem != nil:
		p.front = append(p.front, ref{item: pair.RightItem.ID})
		page = append(page, copyInfo("Right", pair.RightItem, pair.LeftItem)...)
		decide = []widget{
			row(do("Keep left", "keep_left").confirm("Delete right?"), do("Keep both", "keep_both"), do("Keep right", "keep_right").confirm("Delete left?")),
			do("Reject both", "reject_both").confirm("Delete both copies?"),
		}
	case pair.RightRejected != nil:
		p.front = append(p.front, ref{rejected: pair.RightRejected.ID})
		page = append(page,
			widget{Kind: "title", Text: "Right: rejected before"},
			text(about(siteAndType(pair.RightRejected.Platform, pair.RightRejected.MediaType), views.FormatDuration(pair.RightRejected.DurationSeconds))),
		)
		decide = []widget{row(do("Keep left", "keep_left"), do("Reject left", "keep_right").confirm("Delete it?"))}
	}
	if p.lib.Manager.PairHeld(pair) {
		decide = []widget{text("Decided. This waits for a download.")}
	}
	page = append(append(page, divider()), decide...)

	counts, err := p.lib.Store.DuplicatePairCounts(ctx)
	if err != nil {
		return nil, err
	}
	if counts.Queue > 0 && counts.Duplicates > 0 {
		page = append(page, button("Reject all queued copies", "reject-copies").confirm("Reject what the library has?"))
	}
	if counts.Clearable > 0 {
		page = append(page, button("Dismiss similar ones ("+strconv.Itoa(counts.Clearable)+")", "clear-similar").confirm("Dismiss them all?"))
	}
	return append(page, scan...), nil
}

// openPair leads to the pair at a place in the list, which goes round.
func openPair(text string, pairs []int64, at int) widget {
	return open(text, join(pageDuplicates, pairs[(at+len(pairs))%len(pairs)]))
}

// copyInfo tells what speaks for one copy over the other.
func copyInfo(side string, item, other *store.Item) []widget {
	where := strings.ToLower(statusLabel(item.Status))
	if item.Status == store.StatusApproved {
		where = "in the library"
	}
	size := views.FormatResolution(item.Width, item.Height)
	if other != nil && views.PixelCount(item.Width, item.Height) > views.PixelCount(other.Width, other.Height) {
		size += " (larger)"
	}
	lines := []widget{
		{Kind: "title", Text: side + ": " + where},
		text(about(siteAndType(item.Platform, item.MediaType), size, views.FormatDuration(item.DurationSeconds), views.FormatBytes(item.FileSize))),
	}
	if item.Title != "" {
		lines = append(lines, text(short(item.Title, maxTitleText)))
	}
	return lines
}

// siteAndType is like "YouTube short".
func siteAndType(platform, mediaType string) string {
	return platformLabel(platform) + " " + strings.ToLower(views.MediaTypeLabelForPlatform(platform, mediaType))
}

func about(facts ...string) string {
	return strings.Join(slices.DeleteFunc(facts, func(fact string) bool { return fact == "" }), ", ")
}

// resolvePair decides on a pair and goes on with the next one.
func (p *panel) resolvePair(ctx context.Context, id int64, action string, form form) (outcome, error) {
	open, err := p.lib.Store.OpenPairs(ctx)
	if err != nil {
		return outcome{}, err
	}
	result, err := p.lib.Manager.ResolveDuplicatePair(ctx, id, action, form["seen"])
	if err != nil {
		return outcome{}, err
	}
	next := pageDuplicates
	if at := slices.Index(open, id); at >= 0 && len(open) > 1 {
		next = join(pageDuplicates, open[(at+1)%len(open)])
	}
	return outcome{page: next, notice: result.Message}, nil
}

func (p *panel) scanDuplicates(ctx context.Context, form form) (outcome, error) {
	job, err := p.lib.Manager.EnqueueScanDuplicates(ctx, form["similar"] != "")
	if err != nil {
		return outcome{}, err
	}
	if job == 0 {
		return outcome{}, errors.New("sift is already looking for duplicates")
	}
	return outcome{notice: "Looking for duplicates"}, nil
}

func (p *panel) rejectCopies(ctx context.Context) (outcome, error) {
	n, err := p.lib.Manager.RejectIncomingDuplicates(ctx, 0)
	return outcome{notice: "Rejected " + plural(n, "queued item")}, err
}

func (p *panel) clearSimilar(ctx context.Context) (outcome, error) {
	n, err := p.lib.Store.ClearOpenSimilarPairs(ctx)
	return outcome{notice: "Dismissed " + plural(int(n), "pair")}, err
}
