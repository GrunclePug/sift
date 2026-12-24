package plugin

import (
	"context"
	"fmt"

	"github.com/grunclepug/sift/internal/store"
)

// shownJobs is how many lines about pulls and downloads the page has room for.
const shownJobs = 3

// maxJobText keeps each of those within two lines.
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
		Items: []widget{onSelection("Approve", "approve_selected"), onSelection("Reject", "reject_selected")},
	}}
	if len(creators) == 0 {
		return append(page, text("Add a creator, then the pages sift should watch for them."), open("Add a creator", pageCreators)), nil
	}

	page = append(page, button("Pull all", "pull-all"), divider())
	if len(creators) == 1 {
		page = append(page, linkForm(creators[0].ID)...)
	} else {
		page = append(page, text("To save one link, open its creator."))
	}

	page = append(page, pullErrors(creators, jobs)...)
	for _, job := range jobs[:min(shownJobs, len(jobs))] {
		page = append(page, text(short(job.Message, maxJobText)))
	}
	if more := len(jobs) - shownJobs; more > 0 {
		page = append(page, text(fmt.Sprintf("and %d more", more)))
	}
	return page, nil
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
