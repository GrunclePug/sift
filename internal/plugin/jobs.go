package plugin

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

const (
	recentJobs = 100
	listedJobs = 8 // on one page
)

// jobsPage lists what sift is doing, then what it did lately, newest first, and
// what it needs for it.
func (p *panel) jobsPage(ctx context.Context, at int) ([]widget, error) {
	// In this order, one that finishes meanwhile is not listed twice.
	recent, err := p.lib.Store.ListJobs(ctx, recentJobs)
	if err != nil {
		return nil, err
	}
	jobs, err := p.lib.Store.ListActiveJobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, job := range recent {
		if job.Status != store.JobRunning && job.Status != store.JobQueued {
			jobs = append(jobs, job)
		}
	}
	var page []widget
	if len(jobs) == 0 {
		page = append(page, text("sift has not pulled or downloaded anything yet."))
	}
	shown, at := part(jobs, at, listedJobs)
	for _, job := range shown {
		page = append(page, row(open(jobName(job), join(pageJob, job.ID)), jobStatus(job, "")))
	}
	page = append(page, pager(func(at int) string { return join(pageJobs, int64(at)) }, at, listedJobs, len(jobs))...)
	page = append(page, divider())
	var tools []string
	for _, tool := range ingest.CheckTools(p.cfg) {
		if tool.Available {
			tools = append(tools, tool.Name)
		} else {
			page = append(page, problem(tool.Name+" is missing: "+tool.Purpose))
		}
	}
	if len(tools) > 0 {
		page = append(page, text("Installed: "+strings.Join(tools, ", ")))
	}
	return append(page, text("Cookies: "+ingest.DescribeGlobalCookies(p.cfg))), nil
}

func (p *panel) jobPage(ctx context.Context, id int64) ([]widget, error) {
	job, err := p.lib.Store.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	var when string
	if at, err := time.Parse(time.RFC3339, job.CreatedAt); err == nil {
		when = ", " + at.Local().Format("2006-01-02 15:04")
	}
	page := []widget{heading(pageJobs, jobName(job)), jobStatus(job, when)}
	if job.ItemTitle != "" {
		page = append(page, text(short(job.ItemTitle, maxErrorText)))
	}
	if job.Message != "" {
		page = append(page, text(short(job.Message, maxErrorText)))
	}
	if job.ErrorMessage != "" {
		page = append(page, problem(short(job.ErrorMessage, maxErrorText)))
	}
	if job.SourceID > 0 {
		page = append(page, open("Open source", join(pageSource, job.SourceID)))
	}
	if job.Kind == store.JobKindDownload && job.Status == store.JobFailed {
		item, err := p.lib.Store.GetItem(ctx, job.ItemID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if item.Status == store.StatusFailed {
			page = append(page, text("The item waits for review again. Approve it to try once more."))
		}
	}
	return page, nil
}

func jobName(job store.Job) string {
	var name, of string
	switch job.Kind {
	case store.JobKindPull:
		name, of = "Pull", job.CreatorName
		if job.SourceID == 0 {
			name = "Link"
		}
	case store.JobKindDownload:
		name, of = "Download", job.ItemTitle
	case store.JobKindIndex:
		name = "Look for duplicates"
	default:
		name = job.Kind
	}
	if of != "" {
		name += ": " + of
	}
	return short(name, maxNameText)
}

func jobStatus(job store.Job, more string) widget {
	status, tone := job.Status, ""
	switch {
	case status == store.JobCompleted && job.ErrorMessage != "":
		status, tone = "incomplete", "warning"
	case status == store.JobCompleted:
		status = "done"
	case status == store.JobFailed:
		tone = "error"
	case status == store.JobRunning:
		tone = "info"
	}
	line := text(status + more)
	line.Tone = tone
	return line
}
