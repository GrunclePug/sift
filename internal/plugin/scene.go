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

	"github.com/grunclepug/sift/internal/app"
)

// previewWorkers is how many pictures of rejected items are fetched at a time.
const previewWorkers = 4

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
	wall     [4]float32       // where the layout "sift" last put them
	previews map[int64]string // picture files by rejected ID, "" for those without one
	folder   string           // of the pictures, once there are any
	stop     context.CancelFunc
	closed   bool
	fetching sync.WaitGroup
}

func newScene(ctx context.Context, mediaDir string, logger *slog.Logger) *scene {
	return &scene{ctx: ctx, logger: logger, tmp: filepath.Join(mediaDir, "tmp"), previews: make(map[int64]string), stop: func() {}}
}

// show brings items to the front, instead of those that were.
func (s *scene) show(lib *app.App, front []ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || slices.Equal(front, s.front) {
		return
	}
	s.front = front
	s.stop()
	ctx, stop := context.WithCancel(s.ctx)
	s.stop = stop
	wanted := make(chan int64, len(front))
	for _, at := range front {
		if at.rejected > 0 && s.previews[at.rejected] == "" {
			delete(s.previews, at.rejected) // try again
			wanted <- at.rejected
		}
	}
	close(wanted)
	for range min(previewWorkers, len(wanted)) {
		s.fetching.Go(func() { s.fetch(ctx, lib, wanted) })
	}
	lib.Store.Wake()
}

func (s *scene) fetch(ctx context.Context, lib *app.App, wanted <-chan int64) {
	for id := range wanted {
		path, err := s.preview(ctx, lib, id)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.logger.Info("no picture of a rejected item", "rejected", id, "err", err)
		}
		s.mu.Lock()
		s.previews[id] = path
		s.mu.Unlock()
		lib.Store.Wake()
	}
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

// arranged notes where the layout put what stands in front.
func (s *scene) arranged(wall [4]float32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wall = wall
}

// look is a button that shows the user what stands in front.
func (s *scene) look() widget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return widget{
		Kind: "look", Text: "Go to them", Value: axisWall, Look: new(s.wall),
		Hint: `To see them in front, open Catalog and choose the layout "sift".`,
	}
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
