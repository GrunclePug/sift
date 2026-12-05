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

const libraryPerPage = 36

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
		Title:          title,
		ActiveNav:      activeNav,
		Version:        s.version,
		Counts:         counts,
		SpatialURL:     s.spatialDisplayURL(),
		SpatialSession: s.cfg.SpatialSession,
		Notice:         strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:          strings.TrimSpace(r.URL.Query().Get("error")),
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
	statuses := []string{store.StatusPending, store.StatusDownloading, store.StatusFailed}
	onlyDuplicates := false
	switch statusParam {
	case store.StatusPending, store.StatusDownloading, store.StatusFailed:
		statuses = []string{statusParam}
	case "duplicates":
		onlyDuplicates = true
	default:
		statusParam = "active"
	}

	creatorID := parseInt64(q.Get("creator"))
	filter := store.ItemFilter{
		Statuses:       statuses,
		CreatorID:      creatorID,
		Platform:       strings.TrimSpace(q.Get("platform")),
		MediaType:      strings.TrimSpace(q.Get("type")),
		Query:          strings.TrimSpace(q.Get("q")),
		Sort:           "fetched",
		OnlyDuplicates: onlyDuplicates,
		Limit:          100,
	}

	items, total, err := s.store.ListItems(r.Context(), filter)
	if err != nil {
		http.Error(w, "failed to load queue", http.StatusInternalServerError)
		return
	}
	creators, _ := s.store.ListCreators(r.Context())
	categories, _ := s.store.ListCategories(r.Context())

	data := views.QueuePageData{
		Layout:     s.layoutData(r, "Approval Queue", "queue"),
		Items:      items,
		Total:      total,
		Creators:   creators,
		Categories: categories,
		Filter: views.QueueFilterState{
			Status:    statusParam,
			CreatorID: creatorID,
			Platform:  filter.Platform,
			MediaType: filter.MediaType,
			Query:     filter.Query,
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

	item, err := s.manager.ApproveItem(r.Context(), id, catIDs, replaceCats)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "item not found", http.StatusNotFound)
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
		// If immediately approved, remove card from queue; if downloading in background, show updated status card.
		if item.Status == store.StatusApproved {
			w.WriteHeader(http.StatusOK)
			return
		}
		categories, _ := s.store.ListCategories(r.Context())
		s.render(w, r, views.QueueCard(item, categories, false))
		return
	}
	if item.Status == store.StatusApproved {
		redirectWith(w, r, "/queue", fmt.Sprintf("Approved %q", item.Title), "")
	} else {
		redirectWith(w, r, "/queue", fmt.Sprintf("Queued download for %q", item.Title), "")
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
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "item not found", http.StatusNotFound)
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
	filter := store.ItemFilter{
		Statuses:       []string{store.StatusPending},
		CreatorID:      parseInt64(r.FormValue("creator")),
		Platform:       strings.TrimSpace(r.FormValue("platform")),
		MediaType:      strings.TrimSpace(r.FormValue("type")),
		Query:          strings.TrimSpace(r.FormValue("q")),
		OnlyDuplicates: true,
		Limit:          1000,
	}
	items, _, err := s.store.ListItems(r.Context(), filter)
	if err != nil {
		redirectWith(w, r, "/queue", "", err.Error())
		return
	}
	rejected := 0
	for _, it := range items {
		if err := s.manager.RejectItem(r.Context(), it.ID); err == nil {
			rejected++
		}
	}
	redirectWith(w, r, "/queue", fmt.Sprintf("Rejected %d flagged duplicate(s) and tombstoned their links", rejected), "")
}

func (s *Server) handleRejectItem(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "invalid item id", http.StatusBadRequest)
		return
	}
	if err := s.manager.RejectItem(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "item not found", http.StatusNotFound)
			return
		}
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		redirectWith(w, r, "/queue", "", err.Error())
		return
	}
	if isHTMX(r) {
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWith(w, r, "/queue", "Rejected item and recorded source to skip future pulls", "")
}

func (s *Server) handleApproveAll(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	filter := store.ItemFilter{
		Statuses:  []string{store.StatusPending},
		CreatorID: parseInt64(r.FormValue("creator")),
		Platform:  strings.TrimSpace(r.FormValue("platform")),
		MediaType: strings.TrimSpace(r.FormValue("type")),
		Query:     strings.TrimSpace(r.FormValue("q")),
		Limit:     100,
	}
	items, _, err := s.store.ListItems(r.Context(), filter)
	if err != nil {
		redirectWith(w, r, "/queue", "", err.Error())
		return
	}
	approved := 0
	for _, it := range items {
		if _, err := s.manager.ApproveItem(r.Context(), it.ID, nil, false); err == nil {
			approved++
		}
	}
	redirectWith(w, r, "/queue", fmt.Sprintf("Approved %d item(s)", approved), "")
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
	var spatialPath string
	if item.LibraryPath != "" {
		spatialPath, _ = media.MapSpatialPath(s.cfg.MediaDir, s.cfg.SpatialPathPrefix, item.LibraryPath)
	}

	data := views.ItemDetailData{
		Layout:      s.layoutData(r, item.Title, "library"),
		Item:        item,
		Categories:  categories,
		SpatialPath: spatialPath,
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
	s.manager.NotifyCatalogChanged()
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
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	items, err := s.store.ListRejected(r.Context(), query, 250)
	if err != nil {
		http.Error(w, "failed to load rejected sources", http.StatusInternalServerError)
		return
	}
	s.render(w, r, views.RejectedPage(views.RejectedPageData{
		Layout: s.layoutData(r, "Rejected Sources", "rejected"),
		Items:  items,
		Query:  query,
	}))
}

func (s *Server) handleRestoreRejected(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(r.PathValue("id"))
	if err := s.store.Unreject(r.Context(), id); err != nil {
		redirectWith(w, r, "/rejected", "", err.Error())
		return
	}
	redirectWith(w, r, "/rejected", "Removed from rejected list; future pulls may include it again", "")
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
	jobID, err := s.manager.EnqueueIndexLibrary(r.Context())
	if err != nil {
		redirectWith(w, r, "/jobs", "", err.Error())
		return
	}
	if jobID == 0 {
		redirectWith(w, r, "/jobs", "Library fingerprint scan is already running", "")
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
	q := url.Values{}
	if notice != "" {
		q.Set("notice", notice)
	}
	if errMsg != "" {
		q.Set("error", errMsg)
	}
	if enc := q.Encode(); enc != "" {
		target += "?" + enc
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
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
