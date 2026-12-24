package plugin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/sift/internal/ingest"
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
	if len(open) == 0 {
		p.at = pageDuplicates
		return append([]widget{text("No duplicates wait for a decision."), divider()}, scan()...), nil
	}
	at := max(slices.Index(open, id), 0)
	id = open[at]
	p.at = join(pageDuplicates, id)
	pair, err := p.lib.Store.GetDuplicatePair(ctx, id)
	if err != nil {
		return nil, err
	}

	p.front = p.copies(pair)
	page := []widget{
		row(openPair("<", open, at-1), widget{Kind: "title", Text: strconv.Itoa(at+1) + " of " + strconv.Itoa(len(open))}, openPair(">", open, at+1)),
		text(pair.Reason + "."),
		look(len(p.front)),
		// The decision counts for the pair as it is shown here.
		{Kind: "hidden", Name: "seen", Value: pair.State()},
	}
	if pair.LeftItem != nil {
		page = append(page, p.copyInfo("Left", pair.LeftItem, pair.RightItem)...)
	}
	do := func(text, action string) widget { return button(text, action+"/"+strconv.FormatInt(id, 10)) }
	var decide []widget
	switch {
	case pair.RightItem != nil:
		page = append(page, p.copyInfo("Right", pair.RightItem, pair.LeftItem)...)
		decide = []widget{
			row(do("Keep left", "keep_left").confirm("Delete right?"), do("Keep both", "keep_both"), do("Keep right", "keep_right").confirm("Delete left?")),
			do("Reject both", "reject_both").confirm("Delete both copies?"),
		}
	case pair.RightRejected != nil:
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
	return append(page, widget{Kind: "button", Text: "All duplicates", Open: join(pageAllDuplicates, id)}), nil
}

// allDuplicatesPage has what is not about one pair. It leads back to the one
// with this ID.
func (p *panel) allDuplicatesPage(ctx context.Context, id int64) ([]widget, error) {
	counts, err := p.lib.Store.DuplicatePairCounts(ctx)
	if err != nil {
		return nil, err
	}
	copies, seen, err := p.queuedCopies(ctx)
	if err != nil {
		return nil, err
	}
	similar, err := p.lib.Store.CountClearablePairs(ctx, store.DuplicatePairFilter{})
	if err != nil {
		return nil, err
	}
	page := []widget{heading(join(pageDuplicates, id), "All duplicates"), text(plural(counts.Total, "pair") + " to decide on")}
	if len(copies) > 0 {
		page = append(page,
			widget{Kind: "hidden", Name: "seen", Value: seen},
			text("Some queued items are copies of what is in the library or was rejected before."),
			button("Reject the queued copies ("+strconv.Itoa(len(copies))+")", "reject-copies").confirm("Delete the queued copies?"))
	}
	if similar > 0 {
		page = append(page,
			text("Some pairs only look similar. Dismissing them keeps both."),
			button("Dismiss similar ones ("+strconv.Itoa(similar)+")", "clear-similar").confirm("Dismiss them all?"))
	}
	return append(append(page, divider()), scan()...), nil
}

// queuedCopies lists the queued items that are copies, and names them, so that
// only what the user saw is rejected.
func (p *panel) queuedCopies(ctx context.Context) (incoming []ingest.IncomingDuplicate, seen string, err error) {
	incoming, err = p.lib.Manager.IncomingDuplicates(ctx, store.DuplicatePairFilter{})
	var ids []int64
	for _, in := range incoming {
		ids = append(ids, in.ItemID)
	}
	return incoming, names(ids), err
}

// names makes one text of ids, to compare what a page showed with what is there.
func names(ids []int64) string {
	return strings.Trim(fmt.Sprint(ids), "[]")
}

func scan() []widget {
	return []widget{toggle("similar", "Also what only looks similar", false), button("Look for duplicates", "scan-duplicates")}
}

// openPair leads to the pair at a place in the list, which goes round.
func openPair(text string, pairs []int64, at int) widget {
	return open(text, join(pageDuplicates, pairs[(at+len(pairs))%len(pairs)]))
}

// copies lists what the viewer can show of a pair.
func (p *panel) copies(pair store.DuplicatePair) []ref {
	var out []ref
	for _, item := range []*store.Item{pair.LeftItem, pair.RightItem} {
		if item != nil && !p.lib.Manager.FileMissing(*item) {
			out = append(out, ref{item: item.ID})
		}
	}
	if pair.RightRejected != nil {
		out = append(out, ref{rejected: pair.RightRejected.ID})
	}
	return out
}

// copyInfo tells what speaks for one copy over the other.
func (p *panel) copyInfo(side string, item, other *store.Item) []widget {
	note := ""
	if other != nil && views.PixelCount(item.Width, item.Height) > views.PixelCount(other.Width, other.Height) {
		note = " (larger)"
	}
	lines := []widget{
		{Kind: "title", Text: side + ": " + where(*item)},
		text(facts(*item, note)),
	}
	if item.Title != "" {
		lines = append(lines, text(short(item.Title, maxTitleText)))
	}
	if p.lib.Manager.FileMissing(*item) {
		lines = append(lines, problem("Its file is missing."))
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

func (p *panel) rejectCopies(ctx context.Context, form form) (outcome, error) {
	copies, seen, err := p.queuedCopies(ctx)
	if err != nil {
		return outcome{}, err
	}
	if seen != form["seen"] {
		return outcome{}, errors.New("there are other copies now; have another look")
	}
	n := p.lib.Manager.RejectIncomingDuplicates(ctx, copies)
	return outcome{notice: "Rejected " + plural(n, "queued item")}, nil
}

func (p *panel) clearSimilar(ctx context.Context) (outcome, error) {
	n, err := p.lib.Store.ClearOpenSimilarPairs(ctx, store.DuplicatePairFilter{})
	return outcome{notice: "Dismissed " + plural(int(n), "pair")}, err
}
