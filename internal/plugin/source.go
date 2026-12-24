package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/app"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
)

const (
	// settingPath is the setting whose folder the host lets a source read.
	settingPath  = "path"
	settingQueue = "queue"

	readPage  = 1000
	sendBatch = 256

	// settle gathers the many changes a running pull makes into one update.
	settle = 500 * time.Millisecond
	// sendPatience is how long the host may take to accept an update before
	// its session counts as gone. The SDK does not pass on source.release.
	sendPatience = 2 * time.Minute
)

func (p *Plugin) sourceSchema(context.Context, *sp.Context) (*sp.SourceSchema, error) {
	return &sp.SourceSchema{
		Label:       "Sift library",
		Description: "Media approved in sift, and what waits for review",
		Widgets: []any{
			map[string]any{
				"kind": "text", "id": settingPath, "label": "Media folder", "value": p.cfg.MediaDir,
				"detail": "Where sift keeps its media. The viewer may only read files in this folder.",
			},
			map[string]any{
				"kind": "toggle", "id": settingQueue, "label": "Include the review queue", "value": true,
				"detail": "Right-click a queued item to approve or reject it.",
			},
		},
	}, nil
}

func (p *Plugin) sourceValidate(_ context.Context, _ *sp.Context, in *sp.SourceValidateParams) (*sp.SourceValidateResult, error) {
	if err := p.checkFolder(in.Config); err != nil {
		return &sp.SourceValidateResult{Error: new(err.Error())}, nil
	}
	return &sp.SourceValidateResult{Valid: true, Normalized: in.Config}, nil
}

// checkFolder reports a media folder other than the open library's, which the
// host would refuse to read from.
func (p *Plugin) checkFolder(settings map[string]any) error {
	folder, _ := settings[settingPath].(string)
	folder = strings.TrimSpace(folder)
	if rest, ok := strings.CutPrefix(folder, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			folder = filepath.Join(home, rest)
		}
	}
	if folder != "" && realPath(folder) == realPath(p.cfg.MediaDir) {
		return nil
	}
	return fmt.Errorf("the media folder must be %s; to use another library, set DB_PATH and MEDIA_DIR in the .env file next to the plugin", p.cfg.MediaDir)
}

func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// ingest answers a request for the source's items, then keeps them current
// until the host drops the source or appCtx ends.
func (p *Plugin) ingest(appCtx context.Context) sp.SourceHandler {
	return func(ctx context.Context, c *sp.Context, in *sp.SourceIngestParams) (any, error) {
		queue := false
		for _, entry := range in.Entries {
			if err := p.checkFolder(entry.Config); err != nil {
				return nil, err
			}
			if on, ok := entry.Config[settingQueue].(bool); on || !ok {
				queue = true
			}
		}
		var seq uint64
		lib, err := p.library(ctx)
		if errors.Is(err, errInUse) {
			// The host keeps showing the message until the items arrive.
			seq++
			err = c.SendSourceItems(ctx, sp.SourceItemsBatchParams{
				IngestID: in.IngestID, Seq: seq, ProgressMessage: new(errInUse.Error()),
			})
			if err != nil {
				return nil, err
			}
			select {
			case <-p.opened:
				lib = p.lib
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err != nil {
			return nil, err
		}

		f := &feed{
			logger: p.logger,
			seq:    seq,
			items: func(ctx context.Context) ([]sp.SourceItem, int, error) {
				return p.items(ctx, lib, c.Alias(), queue)
			},
			send: func(ctx context.Context, batch sp.SourceItemsBatchParams) error {
				batch.IngestID = in.IngestID
				return c.SendSourceItems(ctx, batch)
			},
			sent: make(map[string][sha256.Size]byte),
		}
		// Subscribing first means a change during the first read is not lost.
		changes, unsubscribe := lib.Store.Subscribe()
		if err := f.update(ctx, true); err != nil {
			unsubscribe()
			return nil, err
		}
		go func() {
			defer unsubscribe()
			if err := f.follow(appCtx, changes); err != nil {
				p.logger.Debug("stopped following the library", "ingest", in.IngestID, "err", err)
			}
		}()
		return nil, nil
	}
}

// feed keeps one of the host's copies of the library current.
type feed struct {
	logger *slog.Logger
	items  func(context.Context) (items []sp.SourceItem, missing int, err error)
	send   func(context.Context, sp.SourceItemsBatchParams) error
	seq    uint64
	// sent holds a digest of each item as the host last got it, by key.
	sent map[string][sha256.Size]byte
}

func (f *feed) follow(ctx context.Context, changes <-chan struct{}) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changes:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(settle):
		}
		sendCtx, cancel := context.WithTimeout(ctx, sendPatience)
		err := f.update(sendCtx, false)
		cancel()
		if err != nil {
			return err
		}
	}
}

// update sends what changed since the last update. The first one also marks
// the source as completely listed.
func (f *feed) update(ctx context.Context, first bool) error {
	items, missing, err := f.items(ctx)
	if err != nil && !first && ctx.Err() == nil {
		f.logger.Warn("read the library; trying again at the next change", "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	var changed []sp.SourceItem
	current := make(map[string][sha256.Size]byte, len(items))
	for _, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return fmt.Errorf("encode item %s: %w", item.ItemKey, err)
		}
		digest := sha256.Sum256(raw)
		current[item.ItemKey] = digest
		if f.sent[item.ItemKey] != digest {
			changed = append(changed, item)
		}
	}
	var removed []string
	for key := range f.sent {
		if _, ok := current[key]; !ok {
			removed = append(removed, key)
		}
	}

	for len(changed) > 0 || len(removed) > 0 || first {
		n, r := min(sendBatch, len(changed)), min(sendBatch, len(removed))
		batch := sp.SourceItemsBatchParams{Items: changed[:n], Removals: removed[:r]}
		changed, removed = changed[n:], removed[r:]
		if first && len(changed) == 0 && len(removed) == 0 {
			batch.Complete, first = true, false
			if missing > 0 {
				batch.Warnings = []string{fmt.Sprintf("%d sift item(s) are left out because their files are missing", missing)}
			}
		}
		f.seq++
		batch.Seq = f.seq
		if err := f.send(ctx, batch); err != nil {
			return err
		}
	}
	f.sent = current
	return nil
}

// items lists the approved library, with queue also what waits for review, and
// what the panel's page puts in front. It counts the items left out because
// they have nothing to show.
func (p *Plugin) items(ctx context.Context, lib *app.App, alias string, queue bool) (items []sp.SourceItem, missing int, err error) {
	front, previews := p.scene.now()
	places := make(map[ref]int, len(front))
	for i, at := range front {
		places[at] = i + 1
	}
	add := func(at ref, item sp.SourceItem) {
		if place := places[at]; place > 0 {
			item.Facets[facetPlace] = strconv.Itoa(place)
			delete(places, at)
		}
		items = append(items, item)
	}

	filter := store.ItemFilter{Statuses: []string{store.StatusApproved}, Sort: "id", Limit: readPage}
	if queue {
		filter.Statuses = append(filter.Statuses, store.StatusPending, store.StatusDownloading, store.StatusFailed)
	}
	for {
		page, _, err := lib.Store.ListItems(ctx, filter)
		if err != nil {
			return nil, 0, err
		}
		for _, item := range page {
			if out, ok := sourceItem(lib.Manager, alias, item); ok {
				add(ref{item: item.ID}, out)
			} else {
				missing++
			}
		}
		if len(page) < readPage {
			break
		}
		filter.AfterID = page[len(page)-1].ID
	}

	// What is left are rejected items, and queued ones without queue.
	for _, at := range front {
		if places[at] == 0 {
			continue
		}
		if at.rejected > 0 {
			rej, err := lib.Store.GetRejectedSource(ctx, at.rejected)
			if err == nil {
				add(at, rejectedItem(alias, rej, previews[at.rejected]))
			} else if !errors.Is(err, store.ErrNotFound) {
				return nil, 0, err
			}
			continue
		}
		item, err := lib.Store.GetItem(ctx, at.item)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, 0, err
		}
		if err == nil && item.Status != store.StatusRejected {
			if out, ok := sourceItem(lib.Manager, alias, item); ok {
				add(at, out)
			}
		}
	}
	return items, missing, nil
}

func (p *Plugin) resolveStream(ctx context.Context, _ *sp.Context, in *sp.MediaResolveStreamParams) (*sp.MediaStream, error) {
	lib, err := p.library(ctx)
	if err != nil {
		return nil, err
	}
	itemID, err := strconv.ParseInt(in.Handle, 10, 64)
	if err != nil {
		return nil, errors.New("not a sift item")
	}
	stream, err := lib.Manager.ResolveStream(ctx, itemID)
	if err != nil {
		return nil, err
	}
	out := &sp.MediaStream{Video: mediaInput(stream.Video)}
	if stream.Audio != nil {
		out.Audio = new(mediaInput(*stream.Audio))
	}
	return out, nil
}

func mediaInput(in ingest.StreamInput) sp.MediaInput {
	out := sp.MediaInput{URL: in.URL, HTTPHeaders: [][2]string{}}
	for name, value := range in.Headers {
		out.HTTPHeaders = append(out.HTTPHeaders, [2]string{name, value})
	}
	return out
}
