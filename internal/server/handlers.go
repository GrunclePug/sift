package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

const (
	libraryPerPage  = 36
	queueBatchLimit = 200
	dupsBatchLimit  = 200
)

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) layoutData(r *http.Request, title, activeNav string) views.LayoutData {
	counts, _ := s.store.Counts(r.Context())
	return views.LayoutData{
		Title:     title,
		ActiveNav: activeNav,
		Version:   s.version,
		Counts:    counts,
		Notice:    strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:     strings.TrimSpace(r.URL.Query().Get("error")),
	}
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, comp templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := comp.Render(r.Context(), w); err != nil {
		s.logger.Error("render template", "path", r.URL.Path, "err", err)
	}
}

// --- Queue ---

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	statusParam := strings.TrimSpace(q.Get("status"))
	if statusParam == "duplicates" {
		http.Redirect(w, r, "/duplicates", http.StatusSeeOther)
		return
	}
	statuses := []string{store.StatusPending, store.StatusDownloading, store.StatusFailed}
	switch statusParam {
	case store.StatusPending, store.StatusDownloading, store.StatusFailed:
		statuses = []string{statusParam}
	default:
		statusParam = "active"
	}

	viewMode := strings.TrimSpace(q.Get("view"))
	if viewMode != "list" {
		viewMode = "review"
	}

	creatorID := parseInt64(q.Get("creator"))
	categoryID := parseInt64(q.Get("cat"))
	var catIDs []int64
	if categoryID > 0 {
		catIDs = []int64{categoryID}
	}

	filter := store.ItemFilter{
		Statuses:          statuses,
		CreatorID:         creatorID,
		Platform:          strings.TrimSpace(q.Get("platform")),
		MediaType:         strings.TrimSpace(q.Get("type")),
		CategoryIDs:       catIDs,
		Query:             strings.TrimSpace(q.Get("q")),
		Sort:              "fetched",
		ExcludeDuplicates: true,
		Limit:             queueBatchLimit,
	}

	items, total, err := s.store.ListItems(r.Context(), filter)
	if err != nil {
		http.Error(w, "failed to load queue", http.StatusInternalServerError)
		return
	}
	// The button for the whole chunk retries failed items only on their own page.
	approve := store.StatusPending
	if statusParam == store.StatusFailed {
		approve = store.StatusFailed
	}
	var approveIDs []int64
	for _, item := range items {
		if item.Status == approve {
			approveIDs = append(approveIDs, item.ID)
		}
	}
	chunks, catChunks, _ := s.store.QueueChunks(r.Context(), statuses, creatorID, categoryID)
	creators, _ := s.store.ListCreators(r.Context())
	categories, _ := s.store.ListCategories(r.Context())

	data := views.QueuePageData{
		Layout:         s.layoutData(r, "Approval Queue", "queue"),
		Items:          items,
		Total:          total,
		HasMore:        total > len(items),
		ApproveIDs:     approveIDs,
		Chunks:         chunks,
		CategoryChunks: catChunks,
		Creators:       creators,
		Categories:     categories,
		Filter: views.QueueFilterState{
			Status:     statusParam,
			View:       viewMode,
			CreatorID:  creatorID,
			CategoryID: categoryID,
			Platform:   filter.Platform,
			MediaType:  filter.MediaType,
			Query:      filter.Query,
		},
	}
	s.render(w, r, views.QueuePage(data))
}

func (s *Server) handleApproveItem(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid item id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	catIDs := parseInt64Slice(r.Form["category_id"])
	replaceCats := r.FormValue("categories_submitted") == "1"
	viewMode := strings.TrimSpace(r.FormValue("view"))
	retURL := safeReturnPath(r.FormValue("return_to"), "/queue")

	item, err := s.manager.ApproveItem(r.Context(), id, catIDs, replaceCats)
	if stalePage(w, r, retURL, err) {
		return
	}
	if err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, retURL, "", err.Error())
		return
	}

	if isHTMX(r) {
		// In direct review mode, always advance to the next item immediately (deferred videos finish in background).
		if item.Status == store.StatusApproved || viewMode == "review" {
			w.WriteHeader(http.StatusOK)
			return
		}
		categories, _ := s.store.ListCategories(r.Context())
		s.render(w, r, views.QueueCard(item, categories, false))
		return
	}
	if item.Status == store.StatusApproved {
		redirectWith(w, r, retURL, fmt.Sprintf("Approved %q", item.Title), "")
	} else {
		redirectWith(w, r, retURL, fmt.Sprintf("Queued download for %q", item.Title), "")
	}
}

func (s *Server) handleReplaceItem(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid item id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	catIDs := parseInt64Slice(r.Form["category_id"])
	replaceCats := r.FormValue("categories_submitted") == "1" && len(catIDs) > 0

	item, err := s.manager.ReplaceDuplicateItem(r.Context(), id, catIDs, replaceCats)
	if stalePage(w, r, "/queue", err) {
		return
	}
	if err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, "/queue", "", err.Error())
		return
	}
	if isHTMX(r) {
		if item.Status == store.StatusApproved {
			w.WriteHeader(http.StatusOK)
			return
		}
		categories, _ := s.store.ListCategories(r.Context())
		s.render(w, r, views.QueueCard(item, categories, false))
		return
	}
	if item.Status == store.StatusApproved {
		redirectWith(w, r, "/queue", fmt.Sprintf("Replaced existing copy with %q", item.Title), "")
	} else {
		redirectWith(w, r, "/queue", fmt.Sprintf("Queued replacement download for %q", item.Title), "")
	}
}

func (s *Server) handleRejectDuplicates(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	retURL := safeReturnPath(r.FormValue("return_to"), "/duplicates")
	pairs, _, err := s.store.ListDuplicatePairs(r.Context(), store.DuplicatePairFilter{
		Status:    store.DupStatusOpen,
		MatchKind: store.DupMatchDuplicate,
		Scope:     "queue",
		CreatorID: parseInt64(r.FormValue("creator")),
		Limit:     1000,
	})
	if err != nil {
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	rejected := 0
	for _, p := range pairs {
		if p.LeftItem == nil {
			continue
		}
		action := ""
		switch {
		case p.RightRejected != nil && p.LeftItem.Undecided():
			action = "keep_right"
		case p.RightItem != nil && p.LeftItem.Status == store.StatusApproved && p.RightItem.Undecided():
			action = "keep_left"
		case p.RightItem != nil && p.RightItem.Status == store.StatusApproved && p.LeftItem.Undecided():
			action = "keep_right"
		default:
			continue
		}
		if _, err := s.manager.ResolveDuplicatePair(r.Context(), p.ID, action, p.State()); err == nil {
			rejected++
		}
	}
	redirectWith(w, r, retURL, fmt.Sprintf("Rejected %d incoming duplicate(s) already matched in your library/rejected list", rejected), "")
}

func (s *Server) handleRejectItem(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid item id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	retURL := safeReturnPath(r.FormValue("return_to"), "/queue")

	if err := s.manager.RejectQueued(r.Context(), id); err != nil {
		if stalePage(w, r, retURL, err) {
			return
		}
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	if isHTMX(r) {
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWith(w, r, retURL, "Rejected item and recorded source to skip future pulls", "")
}

func (s *Server) handleApproveAll(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	retURL := safeReturnPath(r.FormValue("return_to"), "/queue")
	ids := parseInt64Slice(r.Form["id"])
	if len(ids) == 0 {
		redirectWith(w, r, retURL, "", "Nothing to approve")
		return
	}
	status, done := store.StatusPending, "Approved"
	if r.FormValue("status") == store.StatusFailed {
		status, done = store.StatusFailed, "Retrying"
	}
	// The page may be old, so only the items that would still be on it count.
	items, _, err := s.store.ListItems(r.Context(), store.ItemFilter{
		IDs: ids, Statuses: []string{status}, ExcludeDuplicates: true, Sort: "fetched", Limit: len(ids),
	})
	if err != nil {
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	approved := 0
	for _, it := range items {
		if _, err := s.manager.ApproveItem(r.Context(), it.ID, nil, false); err == nil {
			approved++
		}
	}
	redirectWith(w, r, retURL, fmt.Sprintf("%s %d item(s)", done, approved), "")
}

// --- Duplicates & Similarity Review ---

func (s *Server) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := strings.TrimSpace(q.Get("kind"))
	if kind != store.DupMatchDuplicate && kind != store.DupMatchSimilar {
		kind = ""
	}
	scope := strings.TrimSpace(q.Get("scope"))
	if scope != "library" && scope != "queue" {
		scope = ""
	}
	viewMode := strings.TrimSpace(q.Get("view"))
	if viewMode != "list" {
		viewMode = "deck"
	}
	creatorID := parseInt64(q.Get("creator"))

	pairs, total, err := s.store.ListDuplicatePairs(r.Context(), store.DuplicatePairFilter{
		Status:    store.DupStatusOpen,
		MatchKind: kind,
		Scope:     scope,
		CreatorID: creatorID,
		Limit:     dupsBatchLimit,
	})
	if err != nil {
		http.Error(w, "failed to load duplicate pairs", http.StatusInternalServerError)
		return
	}
	pairCounts, _ := s.store.DuplicatePairCounts(r.Context())
	creators, _ := s.store.ListCreators(r.Context())

	held := make(map[int64]bool)
	for _, p := range pairs {
		held[p.ID] = s.manager.PairHeld(p)
	}

	data := views.DuplicatesPageData{
		Held:       held,
		Layout:     s.layoutData(r, "Duplicate Review", "duplicates"),
		Pairs:      pairs,
		Total:      total,
		HasMore:    total > len(pairs),
		PairCounts: pairCounts,
		Creators:   creators,
		Filter: views.DuplicatesFilterState{
			Kind:      kind,
			Scope:     scope,
			CreatorID: creatorID,
			View:      viewMode,
		},
	}
	s.render(w, r, views.DuplicatesPage(data))
}

func (s *Server) handleResolveDuplicate(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid duplicate pair id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	action := strings.TrimSpace(r.FormValue("action"))
	retURL := safeReturnPath(r.FormValue("return_to"), "/duplicates")

	res, err := s.manager.ResolveDuplicatePair(r.Context(), id, action, r.PostForm.Get("seen"))
	if stalePage(w, r, retURL, err) {
		return
	}
	if err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	if isHTMX(r) {
		if res.NeedsRefresh {
			w.Header().Set("HX-Refresh", "true")
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWith(w, r, retURL, res.Message, "")
}

func (s *Server) handleScanDuplicates(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	includeSimilar := strings.TrimSpace(r.FormValue("mode")) == "similar"
	retURL := safeReturnPath(r.FormValue("return_to"), "/jobs")

	jobID, err := s.manager.EnqueueScanDuplicates(r.Context(), includeSimilar)
	if err != nil {
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	if jobID == 0 {
		redirectWith(w, r, "/jobs", "Library duplicate scan is already running", "")
		return
	}
	if includeSimilar {
		redirectWith(w, r, "/jobs", fmt.Sprintf("Started library duplicate & similarity scan job #%d", jobID), "")
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Started library duplicate scan job #%d", jobID), "")
}

func (s *Server) handleClearSimilar(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.ClearOpenSimilarPairs(r.Context())
	if err != nil {
		redirectWith(w, r, "/duplicates", "", err.Error())
		return
	}
	redirectWith(w, r, "/duplicates", fmt.Sprintf("Cleared %d open similar pair(s)", n), "")
}

func safeReturnPath(raw, fallback string) string {
	raw, _, _ = strings.Cut(strings.TrimSpace(raw), "#") // redirects take it for a part of the path
	// "//" starts another site's address, and browsers read a backslash as a slash.
	u, err := url.Parse(raw)
	if err == nil && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && !strings.Contains(u.Path, `\`) {
		return raw
	}
	return fallback
}

// --- Library ---

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page := max(1, int(parseInt64(q.Get("page"))))
	creatorID := parseInt64(q.Get("creator"))
	catIDs := parseInt64Slice(q["cat"])
	sortBy := strings.TrimSpace(q.Get("sort"))
	if sortBy == "" {
		sortBy = "newest"
	}

	filter := store.ItemFilter{
		Statuses:    []string{store.StatusApproved},
		CreatorID:   creatorID,
		Platform:    strings.TrimSpace(q.Get("platform")),
		MediaType:   strings.TrimSpace(q.Get("type")),
		CategoryIDs: catIDs,
		Query:       strings.TrimSpace(q.Get("q")),
		Sort:        sortBy,
		Limit:       libraryPerPage,
		Offset:      (page - 1) * libraryPerPage,
	}

	items, total, err := s.store.ListItems(r.Context(), filter)
	if err != nil {
		http.Error(w, "failed to load library", http.StatusInternalServerError)
		return
	}
	creators, _ := s.store.ListCreators(r.Context())
	categories, _ := s.store.ListCategories(r.Context())

	data := views.LibraryPageData{
		Layout:     s.layoutData(r, "Library", "library"),
		Items:      items,
		Total:      total,
		Creators:   creators,
		Categories: categories,
		Filter: views.LibraryFilterState{
			CreatorID:   creatorID,
			Platform:    filter.Platform,
			MediaType:   filter.MediaType,
			CategoryIDs: catIDs,
			Query:       filter.Query,
			Sort:        sortBy,
		},
		Page:    page,
		PerPage: libraryPerPage,
	}
	s.render(w, r, views.LibraryPage(data))
}

func (s *Server) handleItemDetail(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	item, err := s.store.GetItem(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "failed to load item", http.StatusInternalServerError)
		return
	}
	categories, _ := s.store.ListCategories(r.Context())
	var libraryPath string
	if item.LibraryPath != "" {
		libraryPath, _ = media.ResolveContained(s.cfg.MediaDir, item.LibraryPath)
	}

	data := views.ItemDetailData{
		Layout:      s.layoutData(r, item.Title, "library"),
		Item:        item,
		Categories:  categories,
		LibraryPath: libraryPath,
	}
	s.render(w, r, views.ItemDetailPage(data))
}

func (s *Server) handleItemCategories(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	catIDs := parseInt64Slice(r.Form["category_id"])
	if err := s.store.SetItemCategories(r.Context(), id, catIDs); err != nil {
		redirectWith(w, r, fmt.Sprintf("/library/%d", id), "", err.Error())
		return
	}
	redirectWith(w, r, fmt.Sprintf("/library/%d", id), "Categories updated", "")
}

func (s *Server) handleDeleteItem(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	remember := r.FormValue("remember") != "0"
	if err := s.manager.DeleteItem(r.Context(), id, remember); err != nil {
		redirectWith(w, r, "/library", "", err.Error())
		return
	}
	if remember {
		redirectWith(w, r, "/library", "Removed item and blocked source from future pulls", "")
	} else {
		redirectWith(w, r, "/library", "Removed local copy", "")
	}
}

// --- Creators & Sources ---

func (s *Server) handleCreators(w http.ResponseWriter, r *http.Request) {
	creators, err := s.store.ListCreators(r.Context())
	if err != nil {
		http.Error(w, "failed to load creators", http.StatusInternalServerError)
		return
	}
	categories, _ := s.store.ListCategories(r.Context())
	data := views.CreatorsPageData{
		Layout:        s.layoutData(r, "Creators", "creators"),
		Creators:      creators,
		Categories:    categories,
		GlobalCookies: ingest.DescribeGlobalCookies(s.cfg),
	}
	s.render(w, r, views.CreatorsPage(data))
}

func (s *Server) handleCreateCreator(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	name := r.FormValue("name")
	notes := r.FormValue("notes")
	catIDs := parseInt64Slice(r.Form["category_id"])
	c, err := s.store.CreateCreator(r.Context(), name, notes, catIDs)
	if err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/creators", fmt.Sprintf("Created creator %q", c.Name), "")
}

func (s *Server) handleDeleteCreator(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if err := s.manager.DeleteCreator(r.Context(), id); err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/creators", "Deleted creator and local media", "")
}

func (s *Server) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	creatorID := parseInt64(r.PathValue("id"))
	_ = r.ParseForm()
	platform := strings.TrimSpace(r.FormValue("platform"))
	rawURL := strings.TrimSpace(r.FormValue("input_url"))
	if platform == "" {
		platform = ingest.DetectPlatform(rawURL)
	}
	normURL := ingest.NormalizeSourceInput(platform, rawURL)

	src := store.Source{
		CreatorID:          creatorID,
		Platform:           platform,
		Label:              rawURL,
		InputURL:           normURL,
		IncludeVideos:      r.FormValue("include_videos") == "1",
		IncludeShorts:      r.FormValue("include_shorts") == "1",
		IncludeImages:      r.FormValue("include_images") == "1",
		StageVideos:        r.FormValue("stage_videos") == "1",
		MaxVideoHeight:     int(parseInt64(r.FormValue("max_video_height"))),
		CookiesFromBrowser: strings.TrimSpace(r.FormValue("cookies_from_browser")),
		CookiesFile:        strings.TrimSpace(r.FormValue("cookies_file")),
		Extractor:          strings.TrimSpace(r.FormValue("extractor")),
		Enabled:            true,
	}
	if !src.IncludeVideos && !src.IncludeShorts && !src.IncludeImages {
		redirectWith(w, r, "/creators", "", "Select at least one content type (videos, shorts, or images)")
		return
	}
	if _, err := s.store.CreateSource(r.Context(), src); err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/creators", "Added source", "")
}

func (s *Server) handleUpdateSource(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	existing, err := s.store.GetSource(r.Context(), id)
	if err != nil {
		redirectWith(w, r, "/creators", "", "source not found")
		return
	}
	_ = r.ParseForm()
	platform := strings.TrimSpace(r.FormValue("platform"))
	rawURL := strings.TrimSpace(r.FormValue("input_url"))
	if platform == "" {
		platform = ingest.DetectPlatform(rawURL)
	}
	normURL := ingest.NormalizeSourceInput(platform, rawURL)

	existing.Platform = platform
	existing.Label = rawURL
	existing.InputURL = normURL
	existing.IncludeVideos = r.FormValue("include_videos") == "1"
	existing.IncludeShorts = r.FormValue("include_shorts") == "1"
	existing.IncludeImages = r.FormValue("include_images") == "1"
	existing.StageVideos = r.FormValue("stage_videos") == "1"
	existing.MaxVideoHeight = int(parseInt64(r.FormValue("max_video_height")))
	existing.CookiesFromBrowser = strings.TrimSpace(r.FormValue("cookies_from_browser"))
	existing.CookiesFile = strings.TrimSpace(r.FormValue("cookies_file"))
	existing.Extractor = strings.TrimSpace(r.FormValue("extractor"))
	existing.Enabled = r.FormValue("enabled") == "1"

	if !existing.IncludeVideos && !existing.IncludeShorts && !existing.IncludeImages {
		redirectWith(w, r, "/creators", "", "Select at least one content type (videos, shorts, or images)")
		return
	}
	if err := s.store.UpdateSource(r.Context(), existing); err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/creators", "Updated source", "")
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if err := s.store.DeleteSource(r.Context(), id); err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/creators", "Removed source", "")
}

func (s *Server) handlePullSource(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	_ = r.ParseForm()
	full := r.FormValue("full") == "1"

	var (
		jobID int64
		err   error
	)
	if full {
		jobID, err = s.manager.EnqueuePullSourceFull(r.Context(), id)
	} else {
		jobID, err = s.manager.EnqueuePullSource(r.Context(), id)
	}
	if err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	if jobID == 0 {
		redirectWith(w, r, "/jobs", "Pull already running for this source", "")
		return
	}
	if full {
		redirectWith(w, r, "/jobs", fmt.Sprintf("Started full rescan job #%d", jobID), "")
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Started pull job #%d", jobID), "")
}

func (s *Server) handlePullCreator(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	n, err := s.manager.EnqueuePullCreator(r.Context(), id)
	if err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Queued %d source pull(s)", n), "")
}

func (s *Server) handlePullAll(w http.ResponseWriter, r *http.Request) {
	n, err := s.manager.EnqueuePullAll(r.Context())
	if err != nil {
		redirectWith(w, r, "/jobs", "", err.Error())
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Queued %d source pull(s)", n), "")
}

func (s *Server) handlePullURL(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	creatorID := parseInt64(r.FormValue("creator_id"))
	rawURL := r.FormValue("url")
	stageVideo := r.FormValue("stage_video") == "1"
	jobID, err := s.manager.EnqueueSingleURL(r.Context(), creatorID, rawURL, stageVideo)
	if err != nil {
		redirectWith(w, r, "/creators", "", err.Error())
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Queued URL pull job #%d", jobID), "")
}

// --- Categories, Rejected, Jobs ---

func (s *Server) handleCategories(w http.ResponseWriter, r *http.Request) {
	cats, err := s.store.ListCategories(r.Context())
	if err != nil {
		http.Error(w, "failed to load categories", http.StatusInternalServerError)
		return
	}
	s.render(w, r, views.CategoriesPage(views.CategoriesPageData{
		Layout:     s.layoutData(r, "Categories", "categories"),
		Categories: cats,
	}))
}

func (s *Server) handleCreateCategory(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	c, err := s.store.CreateCategory(r.Context(), r.FormValue("name"), r.FormValue("color"))
	if err != nil {
		redirectWith(w, r, "/categories", "", err.Error())
		return
	}
	redirectWith(w, r, "/categories", fmt.Sprintf("Created category %q", c.Name), "")
}

func (s *Server) handleDeleteCategory(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if err := s.store.DeleteCategory(r.Context(), id); err != nil {
		redirectWith(w, r, "/categories", "", err.Error())
		return
	}
	redirectWith(w, r, "/categories", "Deleted category", "")
}

func (s *Server) handleRejected(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	viewMode := strings.TrimSpace(q.Get("view"))
	if viewMode != "table" {
		viewMode = "review"
	}
	hideAutoDupes := q.Get("manual") == "1"
	filter := store.RejectedFilter{
		Platform:      strings.TrimSpace(q.Get("platform")),
		MediaType:     strings.TrimSpace(q.Get("type")),
		CreatorName:   strings.TrimSpace(q.Get("creator")),
		HideAutoDupes: hideAutoDupes,
		Query:         strings.TrimSpace(q.Get("q")),
		Limit:         250,
	}

	items, total, err := s.store.ListRejectedFiltered(r.Context(), filter)
	if err != nil {
		http.Error(w, "failed to load rejected sources", http.StatusInternalServerError)
		return
	}
	chunks, _ := s.store.RejectedChunks(r.Context(), filter.CreatorName, hideAutoDupes)
	creators, _ := s.store.ListCreators(r.Context())
	categories, _ := s.store.ListCategories(r.Context())

	s.render(w, r, views.RejectedPage(views.RejectedPageData{
		Layout:     s.layoutData(r, "Rejected Sources", "rejected"),
		Items:      items,
		Total:      total,
		HasMore:    total > len(items),
		Chunks:     chunks,
		Creators:   creators,
		Categories: categories,
		Filter: views.RejectedFilterState{
			View:          viewMode,
			Platform:      filter.Platform,
			MediaType:     filter.MediaType,
			CreatorName:   filter.CreatorName,
			HideAutoDupes: hideAutoDupes,
			Query:         filter.Query,
		},
	}))
}

func (s *Server) handleRejectedPreview(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	data, contentType, err := s.manager.FetchRejectedPreview(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.logger.Debug("rejected preview unavailable", "rejected_id", id, "err", err)
		http.Error(w, "preview unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=1800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func (s *Server) handleApproveRejected(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid rejected id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	catIDs := parseInt64Slice(r.Form["category_id"])
	replaceCats := r.FormValue("categories_submitted") == "1" && len(catIDs) > 0
	retURL := safeReturnPath(r.FormValue("return_to"), "/rejected")

	item, err := s.manager.ApproveRejectedSource(r.Context(), id, catIDs, replaceCats)
	if errors.Is(err, store.ErrNotFound) {
		if isHTMX(r) {
			w.WriteHeader(http.StatusOK)
			return
		}
		redirectWith(w, r, retURL, "Item already restored", "")
		return
	}
	if err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	if isHTMX(r) {
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWith(w, r, retURL, fmt.Sprintf("Restored %q and queued download into Library", item.Title), "")
}

func (s *Server) handleRestoreRejected(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	_ = r.ParseForm()
	retURL := safeReturnPath(r.FormValue("return_to"), "/rejected")
	if err := s.store.Unreject(r.Context(), id); err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, retURL, "", err.Error())
		return
	}
	if isHTMX(r) {
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWith(w, r, retURL, "Removed from the rejected list. Pulls can include it again, but an older post needs a Full Rescan of its source.", "")
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListJobs(r.Context(), 100)
	if err != nil {
		http.Error(w, "failed to load jobs", http.StatusInternalServerError)
		return
	}
	s.render(w, r, views.JobsPage(views.JobsPageData{
		Layout:        s.layoutData(r, "Jobs", "jobs"),
		Jobs:          jobs,
		Tools:         ingest.CheckTools(s.cfg),
		GlobalCookies: ingest.DescribeGlobalCookies(s.cfg),
	}))
}

func (s *Server) handleJobsTable(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListJobs(r.Context(), 100)
	if err != nil {
		http.Error(w, "failed to load jobs", http.StatusInternalServerError)
		return
	}
	s.render(w, r, views.JobsTable(jobs))
}

func (s *Server) handleIndexLibrary(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	includeSimilar := strings.TrimSpace(r.FormValue("mode")) == "similar"
	jobID, err := s.manager.EnqueueScanDuplicates(r.Context(), includeSimilar)
	if err != nil {
		redirectWith(w, r, "/jobs", "", err.Error())
		return
	}
	if jobID == 0 {
		redirectWith(w, r, "/jobs", "Library fingerprint scan is already running", "")
		return
	}
	if includeSimilar {
		redirectWith(w, r, "/jobs", fmt.Sprintf("Started library duplicate & similarity scan job #%d", jobID), "")
		return
	}
	redirectWith(w, r, "/jobs", fmt.Sprintf("Started fingerprint & duplicate scan job #%d", jobID), "")
}

// --- Media file streaming ---

func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	item, err := s.store.GetItem(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rel := item.LibraryPath
	if rel == "" {
		rel = item.StagedPath
	}
	s.serveMediaRel(w, r, rel)
}

func (s *Server) handleMediaThumb(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	item, err := s.store.GetItem(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rel := item.ThumbPath
	if rel == "" && item.MediaType == store.MediaImage {
		if item.LibraryPath != "" {
			rel = item.LibraryPath
		} else {
			rel = item.StagedPath
		}
	}
	s.serveMediaRel(w, r, rel)
}

func (s *Server) serveMediaRel(w http.ResponseWriter, r *http.Request, rel string) {
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	abs, err := media.ResolveContained(s.cfg.MediaDir, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, abs)
}

// --- Helpers ---

func isHTMX(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("HX-Request"), "true")
}

func redirectWith(w http.ResponseWriter, r *http.Request, target, notice, errMsg string) {
	http.Redirect(w, r, withMessage(target, notice, errMsg), http.StatusSeeOther)
}

// withMessage returns target, which can have a query of its own, with the
// message for the page to show.
func withMessage(target, notice, errMsg string) string {
	path, query, _ := strings.Cut(target, "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		q = url.Values{}
	}
	for name, message := range map[string]string{"notice": notice, "error": errMsg} {
		q.Del(name)
		if message != "" {
			q.Set(name, message)
		}
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return path
}

// stalePage answers a decision on an item that was decided or removed after
// its page was loaded: it loads the page again and says why. It reports whether
// err is such a case.
func stalePage(w http.ResponseWriter, r *http.Request, retURL string, err error) bool {
	if !errors.Is(err, ingest.ErrDecided) && !errors.Is(err, store.ErrNotFound) {
		return false
	}
	if page, err := url.Parse(r.Header.Get("HX-Current-URL")); err == nil && page.Path != "" {
		retURL = safeReturnPath(page.RequestURI(), retURL)
	}
	const message = "Nothing was changed: this item was already decided or is being downloaded. The page is up to date now."
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", withMessage(retURL, "", message))
		w.WriteHeader(http.StatusConflict)
		return true
	}
	redirectWith(w, r, retURL, "", message)
	return true
}

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func parseInt64Slice(vals []string) []int64 {
	var out []int64
	for _, raw := range vals {
		if n := parseInt64(raw); n > 0 {
			out = append(out, n)
		}
	}
	return out
}
