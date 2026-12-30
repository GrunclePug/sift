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

// bulkApprove is how many items one click approves at most.
const bulkApprove = 100

// maxJobText keeps a line about a pull or download within two lines.
const maxJobText = 90

// reviewPage has the counts, the decision on the selected items, and ways to
// get new ones.
func (p *panel) reviewPage(ctx context.Context) ([]widget, error) {
	counts, err := p.lib.Store.Counts(ctx)
	if err != nil {
		return nil, err
	}
	creators, err := p.lib.Store.ListCreators(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := p.lib.Store.ListActiveJobs(ctx)
	if err != nil {
		return nil, err
	}

	numbers := row(stat("To review", counts.Pending, ""), stat("Library", counts.Approved, ""))
	if counts.Downloading > 0 {
		numbers.Items = append(numbers.Items, stat("Downloading", counts.Downloading, "info"))
	}
	if counts.Failed > 0 {
		numbers.Items = append(numbers.Items, stat("Failed", counts.Failed, "warning"))
	}
	page := []widget{numbers, {
		Kind: "selection", Text: "Select items to approve or reject them.",
		Items: []widget{onSelection("Approve", "approve_selected"), onSelection("Reject", "reject_selected"), editSelected()},
	}}
	if len(creators) == 0 {
		return append(page, text("Add a creator, then the pages sift should watch for them."), open("Add a creator", pageCreators)), nil
	}

	do := row(button("Pull all", "pull-all"))
	if counts.Pending+counts.Failed > 0 {
		do.Items = append(do.Items, open("Approve by kind", pageKinds))
	}
	page = append(page, do, divider())
	if len(creators) == 1 {
		page = append(page, linkForm(creators[0].ID)...)
	} else {
		page = append(page, text("To save one link, open its creator."))
	}

	page = append(page, troubledPulls(creators, jobs)...)
	if len(jobs) > 0 {
		page = append(page, text(short(jobs[0].Message, maxJobText)))
	}
	if len(jobs) > 1 {
		page = append(page, open(fmt.Sprintf("Show all %d jobs", len(jobs)), pageJobs))
	}
	return page, nil
}

// kindsPage approves what waits for review without another look, one kind of
// media at a time. Pairs of duplicates have a page of their own, and so do
// failed downloads.
func (p *panel) kindsPage(ctx context.Context, status string) ([]widget, error) {
	page := []widget{heading(pageReview, "Approve by kind"), text("Approves items without a closer look. It leaves out those that wait under Duplicates.")}
	if status == store.StatusFailed {
		page = []widget{heading(pageKinds, "Failed downloads"), text("Tries to download them once more.")}
	} else {
		status = store.StatusPending
	}
	chunks, _, err := p.lib.Store.QueueChunks(ctx, []string{status}, 0, 0)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		page = append(page, text("Nothing waits here."))
	}
	for _, chunk := range chunks {
		items, total, err := p.lib.Store.ListItems(ctx, ofKind(status, chunk.Platform, chunk.MediaType))
		if err != nil {
			return nil, err
		}
		ids := make([]int64, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		count := strconv.Itoa(len(ids))
		if len(ids) < total {
			count += " of " + strconv.Itoa(total)
		}
		kind := chunk.Platform + "/" + chunk.MediaType
		question := "Approve " + plural(len(ids), "item") + "?"
		if status == store.StatusFailed {
			question = "Try " + plural(len(ids), "item") + " again?"
		}
		approve := button(views.ChunkLabel(chunk.Platform, chunk.MediaType)+" ("+count+")", "approve-kind/"+status+"/"+kind).confirm(question)
		approve.Name, approve.Value = kind, names(ids)
		page = append(page, approve)
	}
	if status == store.StatusPending {
		failed, _, err := p.lib.Store.QueueChunks(ctx, []string{store.StatusFailed}, 0, 0)
		if err != nil {
			return nil, err
		}
		if len(failed) > 0 {
			page = append(page, divider(), open("Failed downloads", pageKinds+"/"+store.StatusFailed))
		}
	}
	return page, nil
}

// ofKind selects what one click approves: the oldest items, or those that were
// tried the longest ago.
func ofKind(status, platform, mediaType string) store.ItemFilter {
	order := "id"
	if status == store.StatusFailed {
		order = "tried"
	}
	return store.ItemFilter{
		Statuses: []string{status}, Platform: platform, MediaType: mediaType, ExcludeDuplicates: true, Sort: order, Limit: bulkApprove,
	}
}

// approveKind approves the items of a kind that the page counted, except for
// those that were decided or turned out to be duplicates since.
func (p *panel) approveKind(ctx context.Context, status, platform, mediaType string, form form) (outcome, error) {
	ids := strings.Fields(form[platform+"/"+mediaType])
	approved := 0
	var failed error // the last one; the others still get their turn
	for _, id := range ids[:min(bulkApprove, len(ids))] {
		id, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return outcome{}, err
		}
		// Approving takes a while, and a pull can find a duplicate meanwhile.
		filter := ofKind(status, platform, mediaType)
		filter.IDs = []int64{id}
		items, _, err := p.lib.Store.ListItems(ctx, filter)
		if err == nil && len(items) > 0 {
			_, err = p.lib.Manager.ApproveItem(ctx, id, nil, false)
		}
		if errors.Is(err, ingest.ErrDecided) || errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			failed = err
			continue
		}
		approved += len(items)
	}
	done := plural(len(ids), "item")
	if approved < len(ids) {
		done = strconv.Itoa(approved) + " of " + done
	}
	if status == store.StatusFailed {
		done = "Trying again: " + done
	} else {
		done = "Approved " + done
	}
	if failed != nil {
		return outcome{}, fmt.Errorf("%s: %w", done, failed)
	}
	return outcome{notice: done}, nil
}

// linkForm saves a single video or post of a creator.
func linkForm(creatorID int64) []widget {
	do := join("pull-link", creatorID)
	link := field("link", "Save one link", "", "Address of a video or post")
	link.Do = do
	return []widget{link, toggle("stage", "Download videos before review", false), button("Save link", do)}
}

// troubledPulls leads to the sources whose last pull went wrong, unless they are
// off or being pulled again. Those that were only interrupted can wait for the others.
func troubledPulls(creators []store.Creator, jobs []store.Job) []widget {
	var failed []store.Source
	for _, creator := range creators {
		for _, src := range creator.Sources {
			if pullTrouble(src) != "" && !pulling(jobs, src.ID) {
				failed = append(failed, src)
			}
		}
	}
	trouble := worstTrouble(failed)
	if trouble == "" {
		return nil
	}
	if trouble != pullInterrupted {
		failed = slices.DeleteFunc(failed, func(src store.Source) bool { return pullTrouble(src) == pullInterrupted })
	}
	which, was, page := fmt.Sprintf("The last pulls of %d sources", len(failed)), "were", pageCreators
	if len(failed) == 1 {
		src := failed[0]
		which, was, page = "The last pull of "+short(src.CreatorName, maxNameText)+" on "+sourceName(src), "was", join(pageSource, src.ID)
	}
	line := problem(which + " had errors.")
	switch trouble {
	case pullNoLogin:
		line = problem(which + " had errors: not logged in.")
	case pullInterrupted:
		line = text(which + " " + was + " interrupted.")
	}
	return []widget{line, open("Show", page)}
}

func (p *panel) pullAll(ctx context.Context) (outcome, error) {
	n, err := p.lib.Manager.EnqueuePullAll(ctx)
	return pullStarted(n), err
}

func pullStarted(sources int) outcome {
	if sources == 0 {
		return outcome{notice: "Nothing to pull: every source is off or already being pulled"}
	}
	return outcome{notice: "Pulling from " + plural(sources, "source")}
}

func (p *panel) pullLink(ctx context.Context, creatorID int64, form form) (outcome, error) {
	if _, err := p.lib.Manager.EnqueueSingleURL(ctx, creatorID, form["link"], form["stage"] != ""); err != nil {
		return outcome{}, err
	}
	return outcome{notice: "Getting the link. Its items will wait for review.", saved: true}, nil
}
