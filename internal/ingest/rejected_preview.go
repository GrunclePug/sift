package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/store"
)

const (
	maxRejectedPreviewBytes = 12 * 1024 * 1024
	previewCacheTTL         = 30 * time.Minute
	previewCacheMaxEntries  = 2000
)

type cachedPreview struct {
	ThumbURL       string
	RemoteMediaURL string
	Width          int
	Height         int
	ExpiresAt      time.Time
}

// FetchRejectedPreview streams an image preview for a rejected source directly
// in memory without saving denied files to disk. Uses YouTube permanent thumbs,
// live stored image URLs, or single-post metadata resolution (cached per
// carousel post in RAM so multi-slide posts only query once).
func (m *Manager) FetchRejectedPreview(ctx context.Context, rejectedID int64) ([]byte, string, error) {
	rej, err := m.store.GetRejectedSource(ctx, rejectedID)
	if err != nil {
		return nil, "", err
	}

	// 1) In-memory preview cache (populated by earlier slides of the same post/carousel).
	if cached, ok := m.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok && cached.ThumbURL != "" {
		if data, ct, err := m.fetchPreviewImageBytes(ctx, cached.ThumbURL, rej); err == nil {
			return data, ct, nil
		}
	}

	// 2) YouTube permanent public thumbnail (no subprocess or auth needed).
	if rej.Platform == store.PlatformYouTube && rej.SourceItemID != "" {
		ytThumb := fmt.Sprintf("https://i.ytimg.com/vi/%s/hqdefault.jpg", url.PathEscape(rej.SourceItemID))
		if data, ct, err := m.fetchPreviewImageBytes(ctx, ytThumb, rej); err == nil {
			m.putCachedPreview(rej.SourceURL, rej.SourceItemID, cachedPreview{ThumbURL: ytThumb})
			return data, ct, nil
		}
	}

	// 3) Stored image CDN URL fast path (works immediately for Twitter/X and unexpired Instagram images).
	if rej.MediaType == store.MediaImage && rej.RemoteMediaURL != "" && !strings.HasPrefix(rej.RemoteMediaURL, "ytdl:") {
		if data, ct, err := m.fetchPreviewImageBytes(ctx, rej.RemoteMediaURL, rej); err == nil {
			m.putCachedPreview(rej.SourceURL, rej.SourceItemID, cachedPreview{
				ThumbURL:       rej.RemoteMediaURL,
				RemoteMediaURL: rej.RemoteMediaURL,
			})
			return data, ct, nil
		}
	}

	// 4) On-demand single-post metadata resolution (no media download) with per-URL coalescing.
	if err := m.resolvePostPreviews(ctx, rej); err != nil {
		return nil, "", err
	}
	if cached, ok := m.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok && cached.ThumbURL != "" {
		return m.fetchPreviewImageBytes(ctx, cached.ThumbURL, rej)
	}
	return nil, "", errors.New("no preview image available for rejected source")
}

// ApproveRejectedSource removes a tombstone from rejected_sources and approves
// the item directly into the library (triggering a background download without
// leaving the item sitting in /queue).
func (m *Manager) ApproveRejectedSource(ctx context.Context, rejectedID int64, categoryIDs []int64, replaceCats bool) (store.Item, error) {
	rej, err := m.store.GetRejectedSource(ctx, rejectedID)
	if err != nil {
		return store.Item{}, err
	}

	freshRemote := rej.RemoteMediaURL
	if cached, ok := m.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok && cached.RemoteMediaURL != "" {
		freshRemote = cached.RemoteMediaURL
	}

	creatorID := rej.CreatorID
	if creatorID <= 0 && rej.CreatorName != "" {
		if c, err := m.store.FindCreatorByName(ctx, rej.CreatorName); err == nil {
			creatorID = c.ID
		}
	}
	if creatorID <= 0 {
		if creators, err := m.store.ListCreators(ctx); err == nil && len(creators) == 1 {
			creatorID = creators[0].ID
		}
	}
	if creatorID <= 0 {
		return store.Item{}, errors.New("no matching creator found to receive restored item")
	}

	title := stripAutoRejectPrefix(rej.Title)
	if title == "" {
		title = rej.SourceItemID
	}
	itemID, err := m.store.PrepareRejectedForApproval(ctx, rej, creatorID, title, freshRemote)
	if err != nil {
		return store.Item{}, err
	}

	return m.ApproveItem(ctx, itemID, categoryIDs, replaceCats)
}

func (m *Manager) resolvePostPreviews(ctx context.Context, rej store.RejectedSource) error {
	postURL := strings.TrimSpace(rej.SourceURL)
	if postURL == "" {
		return errors.New("rejected source has no URL")
	}

	// Coalesce concurrent requests for slides of the same post/carousel.
	m.previewMu.Lock()
	if ch, active := m.previewInflight[postURL]; active {
		m.previewMu.Unlock()
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan struct{})
	m.previewInflight[postURL] = done
	m.previewMu.Unlock()

	defer func() {
		m.previewMu.Lock()
		delete(m.previewInflight, postURL)
		close(done)
		m.previewMu.Unlock()
	}()

	// Re-check cache in case another goroutine just populated it.
	if cached, ok := m.getCachedPreview(rej.SourceURL, rej.SourceItemID); ok && cached.ThumbURL != "" {
		return nil
	}

	src := store.Source{
		Platform: rej.Platform,
		InputURL: postURL,
	}
	if rej.SourceID > 0 {
		if loaded, err := m.store.GetSource(ctx, rej.SourceID); err == nil {
			src = loaded
		}
	}

	target := PullTarget{URL: postURL}
	var entries []DiscoveredEntry
	var err error
	if ResolveExtractor(src) == store.ExtractorGalleryDL {
		entries, err = DiscoverGalleryDL(ctx, m.cfg, src, target)
	} else {
		entries, err = DiscoverYTDLP(ctx, m.cfg, src, target)
	}
	if len(entries) == 0 {
		if err != nil {
			return err
		}
		return errors.New("extractor returned no preview metadata")
	}

	rejected := rejectedItem(rej)
	matchedExact := false
	for _, e := range entries {
		thumb := e.ThumbURL
		if thumb == "" && e.MediaType == store.MediaImage {
			thumb = strings.TrimPrefix(e.RemoteMediaURL, "ytdl:")
		}
		if thumb == "" {
			continue
		}
		isRejected := e.is(rejected)
		ids := []string{e.SourceItemID}
		if e.File == "" {
			ids = append(ids, e.oldIDs()...)
		}
		// The other files and videos there may have had the same ID.
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == rej.SourceItemID })
		if isRejected {
			ids = append(ids, rej.SourceItemID)
		}
		for _, id := range ids {
			m.putCachedPreview(rej.SourceURL, id, cachedPreview{
				ThumbURL:       thumb,
				RemoteMediaURL: e.RemoteMediaURL,
				Width:          e.Width,
				Height:         e.Height,
			})
		}
		matchedExact = matchedExact || isRejected
	}

	// The extractor or sift may have changed how it forms IDs. Of several files,
	// or stories, there is no telling which one it was. A video that was found with
	// an ID of its site still has that, unless it is what a link leads to.
	if matchedExact || len(entries) != 1 || fileInPost(entries[0].item()) != fileInPost(rejected) || isStory(rejected) {
		return nil
	}
	video, _, err := m.videoToOpen(ctx, m.itemSource(ctx, rejected), rejected)
	if err != nil {
		return err
	}
	isLink := video.alone || len(video.ids) == 0 && video.name == ""
	ids, _ := videoIDs(rejected)
	found, _ := videoIDs(entries[0].item())
	isSame := slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(found, id) })
	hasID := rejected.Platform == store.PlatformGeneric && len(ids) > 0 && (!isLink || strings.HasPrefix(rejected.RemoteMediaURL, "ytdl:"))
	if isSame || !hasID && (isLink || entries[0].mayBe(rejected)) {
		first := entries[0]
		thumb := first.ThumbURL
		if thumb == "" && first.MediaType == store.MediaImage {
			thumb = strings.TrimPrefix(first.RemoteMediaURL, "ytdl:")
		}
		if thumb != "" {
			m.putCachedPreview(rej.SourceURL, rej.SourceItemID, cachedPreview{
				ThumbURL:       thumb,
				RemoteMediaURL: first.RemoteMediaURL,
				Width:          first.Width,
				Height:         first.Height,
			})
		}
	}
	return nil
}

// rejectedItem returns what is left of an item to tell where its file is.
func rejectedItem(rej store.RejectedSource) store.Item {
	return store.Item{
		Platform: rej.Platform, SourceID: rej.SourceID, SourceItemID: rej.SourceItemID, SourceURL: rej.SourceURL, CanonicalURL: rej.CanonicalURL,
		MediaType: rej.MediaType, RemoteMediaURL: rej.RemoteMediaURL,
	}
}

func (m *Manager) fetchPreviewImageBytes(ctx context.Context, rawURL string, rej store.RejectedSource) ([]byte, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, "", fmt.Errorf("unsupported preview URL %q", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	item := rejectedItem(rej)
	req.Header.Set("Referer", referrer(rawURL, item, m.itemSource(ctx, item)))

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("preview HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRejectedPreviewBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > maxRejectedPreviewBytes {
		return nil, "", errors.New("preview body empty or exceeds limit")
	}

	ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if !strings.HasPrefix(ct, "image/") {
		detected := http.DetectContentType(data)
		if strings.HasPrefix(detected, "image/") {
			ct = detected
		} else {
			return nil, "", fmt.Errorf("upstream preview is not an image (%q)", ct)
		}
	}
	return data, ct, nil
}

func previewCacheKey(postURL, sourceItemID string) string {
	return postURL + " " + sourceItemID
}

func (m *Manager) getCachedPreview(postURL, sourceItemID string) (cachedPreview, bool) {
	m.previewMu.Lock()
	defer m.previewMu.Unlock()
	v, ok := m.previewCache[previewCacheKey(postURL, sourceItemID)]
	if !ok || time.Now().After(v.ExpiresAt) {
		return cachedPreview{}, false
	}
	return v, true
}

func (m *Manager) putCachedPreview(postURL, sourceItemID string, entry cachedPreview) {
	if sourceItemID == "" {
		return
	}
	entry.ExpiresAt = time.Now().Add(previewCacheTTL)
	m.previewMu.Lock()
	defer m.previewMu.Unlock()
	if len(m.previewCache) >= previewCacheMaxEntries {
		now := time.Now()
		for k, v := range m.previewCache {
			if now.After(v.ExpiresAt) {
				delete(m.previewCache, k)
			}
		}
		if len(m.previewCache) >= previewCacheMaxEntries {
			clear(m.previewCache)
		}
	}
	m.previewCache[previewCacheKey(postURL, sourceItemID)] = entry
}

func stripAutoRejectPrefix(title string) string {
	for _, p := range []string{"[Exact duplicate] ", "[Replaced by higher-quality copy] "} {
		if after, ok := strings.CutPrefix(title, p); ok {
			return strings.TrimSpace(after)
		}
	}
	return strings.TrimSpace(title)
}
