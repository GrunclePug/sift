package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/grunclepug/sift/internal/store"
	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"
)

// shownJobs is how many lines about pulls and downloads the panel has room for.
const shownJobs = 3

type httpBody struct {
	Format string `json:"format"`
	Value  any    `json:"value"`
}

type httpResult struct {
	Status int      `json:"status"`
	Body   httpBody `json:"body"`
}

// panelStatus is what sift's panel shows.
type panelStatus struct {
	Waiting     int      `json:"waiting"`
	Downloading int      `json:"downloading"`
	Failed      int      `json:"failed"`
	Library     int      `json:"library"`
	Duplicates  int      `json:"duplicates"`
	Jobs        int      `json:"jobs"`
	JobLines    []string `json:"job_lines"`
}

// handleHTTP answers the routes the manifest declares, for sift's panel.
func (p *Plugin) handleHTTP(ctx context.Context, _ *sp.Context, raw json.RawMessage, _ *sp.MessageAttachments) (any, error) {
	var in struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, sp.NewRPCError(sp.CodeInvalidParams, err.Error())
	}
	var (
		value any
		err   error
	)
	switch in.Method + " " + in.Path {
	case "GET /sift/status":
		value, err = p.status(ctx)
	case "POST /sift/pull":
		value, err = p.pullAll(ctx)
	default:
		return reply(http.StatusNotFound, map[string]string{"error": "no such route"}), nil
	}
	if err != nil {
		return reply(http.StatusServiceUnavailable, map[string]string{"error": err.Error()}), nil
	}
	return reply(http.StatusOK, value), nil
}

func reply(status int, value any) httpResult {
	return httpResult{Status: status, Body: httpBody{Format: "json", Value: value}}
}

func (p *Plugin) status(ctx context.Context) (panelStatus, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return panelStatus{}, err
	}
	counts, err := lib.Store.Counts(ctx)
	if err != nil {
		return panelStatus{}, err
	}
	jobs, err := lib.Store.ListActiveJobs(ctx)
	if err != nil {
		return panelStatus{}, err
	}
	out := panelStatus{
		Waiting:     counts.Pending,
		Downloading: counts.Downloading,
		Failed:      counts.Failed,
		Library:     counts.Approved,
		Duplicates:  counts.OpenDuplicatePairs,
		Jobs:        len(jobs),
		JobLines:    []string{},
	}
	for _, job := range jobs[:min(shownJobs, len(jobs))] {
		out.JobLines = append(out.JobLines, job.Message)
	}
	if len(jobs) < shownJobs {
		sources, err := lib.Store.ListEnabledSources(ctx)
		if err != nil {
			return panelStatus{}, err
		}
		if line := pullErrors(sources, jobs); line != "" {
			out.JobLines = append(out.JobLines, line)
		}
	}
	return out, nil
}

// pullErrors tells which sources had errors in their last pull, unless they
// are being pulled again.
func pullErrors(sources []store.Source, jobs []store.Job) string {
	var failed []string
	for _, src := range sources {
		pulling := slices.ContainsFunc(jobs, func(job store.Job) bool {
			return job.Kind == store.JobKindPull && job.SourceID == src.ID
		})
		if src.LastError != "" && !pulling {
			failed = append(failed, src.CreatorName+" "+src.Label)
		}
	}
	switch len(failed) {
	case 0:
		return ""
	case 1:
		return "The last pull of " + failed[0] + " had errors. Open sift for details."
	default:
		return fmt.Sprintf("The last pulls of %d sources had errors. Open sift for details.", len(failed))
	}
}

func (p *Plugin) pullAll(ctx context.Context) (map[string]string, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return nil, err
	}
	queued, err := lib.Manager.EnqueuePullAll(ctx)
	if err != nil {
		return nil, err
	}
	message := fmt.Sprintf("Pulling from %d source(s)", queued)
	if queued == 0 {
		message = "Nothing to pull: every source is off or already being pulled"
	}
	return map[string]string{"message": message}, nil
}
