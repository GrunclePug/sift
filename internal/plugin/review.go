package plugin

import (
	"context"
	"fmt"
	"strconv"

	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

const (
	// bulkApprove is how many items one click approves at most.
	bulkApprove = 100
	// maxDownloads is how many may wait. sift's queue has room for 256, and
	// what does not fit fails.
	maxDownloads = 200
)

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

	page = append(page, pullErrors(creators, jobs)...)
	if len(jobs) > 0 {
		page = append(page, text(short(jobs[0].Message, maxJobText)))
	}
	if len(jobs) > 1 {
		page = append(page, open(fmt.Sprintf("Show all %d jobs", len(jobs)), pageJobs))
	}
	return page, nil
}

// kindsPage approves what waits for review without another look, one kind of
// media at a time. Pairs of duplicates have a page of their own.
func (p *panel) kindsPage(ctx context.Context) ([]widget, error) {
	page := []widget{heading(pageReview, "Approve by kind"), text("Approves items without a closer look. It leaves out those that wait under Duplicates.")}
	found := false
	for _, group := range []struct{ status, title string }{
		{store.StatusPending, ""}, {store.StatusFailed, "Try failed downloads again"},
	} {
		chunks, _, err := p.lib.Store.QueueChunks(ctx, []string{group.status}, 0, 0)
		if err != nil {
			return nil, err
		}
		if len(chunks) > 0 && group.title != "" {
			page = append(page, divider(), widget{Kind: "title", Text: group.title})
		}
		for _, chunk := range chunks {
			found = true
			n := min(chunk.Count, bulkApprove)
			count := strconv.Itoa(n)
			if n < chunk.Count {
				count += " of " + strconv.Itoa(chunk.Count)
			}
			page = append(page, button(
				views.ChunkLabel(chunk.Platform, chunk.MediaType)+" ("+count+")",
				fmt.Sprintf("approve-kind/%s/%s/%s/%d", group.status, chunk.Platform, chunk.MediaType, n),
			).confirm("Approve "+plural(n, "item")+"?"))
		}
	}
	if !found {
		page = append(page, text("Nothing waits here."))
	}
	return page, nil
}

// approveKind approves the first n items of a kind, which are those the page
// counted: new ones come last.
func (p *panel) approveKind(ctx context.Context, status, platform, mediaType string, n int) (outcome, error) {
	counts, err := p.lib.Store.Counts(ctx)
	if err != nil {
		return outcome{}, err
	}
	n = min(n, bulkApprove, maxDownloads-counts.Downloading)
	if n <= 0 {
		return outcome{}, fmt.Errorf("sift still downloads %s; try again later", plural(counts.Downloading, "item"))
	}
	items, _, err := p.lib.Store.ListItems(ctx, store.ItemFilter{
		Statuses: []string{status}, Platform: platform, MediaType: mediaType, ExcludeDuplicates: true, Sort: "id", Limit: n,
	})
	if err != nil {
		return outcome{}, err
	}
	approved := 0
	for _, item := range items {
		if !item.Undecided() {
			continue
		}
		if _, approveErr := p.lib.Manager.ApproveItem(ctx, item.ID, nil, false); approveErr != nil {
			err = approveErr
			continue
		}
		approved++
	}
	if err != nil {
		return outcome{}, fmt.Errorf("approved %s; the rest failed: %w", plural(approved, "item"), err)
	}
	return outcome{notice: "Approved " + plural(approved, "item")}, nil
}

// linkForm saves a single video or post of a creator.
func linkForm(creatorID int64) []widget {
	do := join("pull-link", creatorID)
	link := field("link", "Save one link", "", "Address of a video or post")
	link.Do = do
	return []widget{link, toggle("stage", "Download videos before review", false), button("Save link", do)}
}

// pullErrors leads to the sources that had errors in their last pull, unless
// they are off or being pulled again.
func pullErrors(creators []store.Creator, jobs []store.Job) []widget {
	var failed []store.Source
	for _, creator := range creators {
		for _, src := range creator.Sources {
			if hasError(src) && !pulling(jobs, src.ID) {
				failed = append(failed, src)
			}
		}
	}
	switch len(failed) {
	case 0:
		return nil
	case 1:
		return []widget{
			problem("The last pull of " + short(failed[0].CreatorName, maxNameText) + " on " + sourceName(failed[0]) + " had errors."),
			open("Show", join(pageSource, failed[0].ID)),
		}
	default:
		return []widget{
			problem(fmt.Sprintf("The last pulls of %d sources had errors.", len(failed))),
			open("Show", pageCreators),
		}
	}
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
