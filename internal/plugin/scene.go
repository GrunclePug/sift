package plugin

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/grunclepug/sift/internal/app"
)

const (
	// previewWorkers is how many pictures of rejected items are fetched at a
	// time, and previewPatience how long one may take.
	previewWorkers  = 4
	previewPatience = time.Minute
)

// ref names an item, or a rejected one that is no longer an item.
type ref struct{ item, rejected int64 }

// scene is what the panel's page puts in front of everything else in the
// viewer: the copies of a pair, or some of the rejected items. Rejected items
// have no file, so their pictures are fetched when they are shown and kept
// until sift stops.
type scene struct {
	ctx    context.Context // ends with the plugin
	logger *slog.Logger
	tmp    string

	mu       sync.Mutex
	front    []ref
	previews map[int64]string // picture files by rejected ID, "" for those without one
	folder   string           // of the pictures, once there are any
	closed   bool
	loading  map[int64]bool // rejected IDs whose pictures are being fetched
	workers  int            // that fetch them
	fetching sync.WaitGroup
}

func newScene(ctx context.Context, mediaDir string, logger *slog.Logger) *scene {
	return &scene{ctx: ctx, logger: logger, tmp: filepath.Join(mediaDir, "tmp"), previews: make(map[int64]string), loading: make(map[int64]bool)}
}

// show brings items to the front, instead of those that were.
func (s *scene) show(lib *app.App, front []ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || slices.Equal(front, s.front) {
		return
	}
	for _, at := range front {
		if s.previews[at.rejected] == "" && !slices.Contains(s.front, at) {
			delete(s.previews, at.rejected) // try again
		}
	}
	s.front = front
	for ; s.workers < previewWorkers; s.workers++ {
		s.fetching.Go(func() { s.fetch(lib) })
	}
	lib.Store.Wake()
}

// fetch gets pictures until every item in front has one or cannot have one. It
// finishes those that are no longer in front, since they may be soon again.
func (s *scene) fetch(lib *app.App) {
	for id := s.wanted(); id > 0; id = s.wanted() {
		ctx, done := context.WithTimeout(s.ctx, previewPatience)
		path, err := s.preview(ctx, lib, id)
		done()
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			s.logger.Info("no picture of a rejected item", "rejected", id, "err", err)
		}
		s.mu.Lock()
		s.previews[id] = path
		delete(s.loading, id)
		s.mu.Unlock()
		lib.Store.Wake()
	}
}

// wanted returns the next rejected item to get a picture of, for the worker
// that asks. The worker must stop when it gets 0.
func (s *scene) wanted() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, at := range s.front {
		if _, done := s.previews[at.rejected]; at.rejected > 0 && !done && !s.loading[at.rejected] {
			s.loading[at.rejected] = true
			return at.rejected
		}
	}
	s.workers--
	return 0
}

// preview saves the picture of a rejected item to a temporary file.
func (s *scene) preview(ctx context.Context, lib *app.App, id int64) (string, error) {
	data, _, err := lib.Manager.FetchRejectedPreview(ctx, id)
	if err != nil {
		return "", err
	}
	// The type that its site claims could say anything.
	ext, ok := map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "image/gif": ".gif"}[http.DetectContentType(data)]
	if !ok {
		return "", errors.New("the picture has an unknown format")
	}
	folder, err := s.previewFolder()
	if err != nil {
		return "", err
	}
	path := filepath.Join(folder, strconv.FormatInt(id, 10)+ext)
	return path, os.WriteFile(path, data, 0o600)
}

func (s *scene) previewFolder() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if s.folder == "" {
		// The next start removes folders with this prefix if this one can't.
		s.folder, err = os.MkdirTemp(s.tmp, "sift-previews-")
	}
	return s.folder, err
}

// pictures counts, of the items that a page wants in front, those whose picture
// is on its way and those that have none.
func (s *scene) pictures(front []ref) (loading, without int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, at := range front {
		path, done := s.previews[at.rejected]
		switch {
		case !done:
			loading++
		case path == "":
			without++
		}
	}
	return loading, without
}

// now returns what stands in front, and the pictures there are.
func (s *scene) now() (front []ref, previews map[int64]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.front, maps.Clone(s.previews)
}

// close removes the pictures. The context of the scene must have ended.
func (s *scene) close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.fetching.Wait()
	if s.folder == "" {
		return nil
	}
	return os.RemoveAll(s.folder)
}
