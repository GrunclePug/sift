// Package plugin runs sift as a plugin of Mixed-Media-Spatial-Renderer. The
// viewer's host starts the sift binary and talks to it over a socket: it asks
// for the library's items, runs the right-click actions, and passes on
// requests from sift's panel.
package plugin

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/app"
	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

const (
	id = "sift"

	// openRetry is how often to try the library again while another sift has it.
	openRetry = time.Second
	// openPatience is how long a request waits for the library to open.
	openPatience = 3 * time.Second
	// closeGrace fits in the five seconds the host gives a plugin to stop.
	closeGrace = 2 * time.Second
)

var errInUse = errors.New("another sift has this library open; close it to use it here")

// Hosted reports whether the viewer's host started this process.
func Hosted() bool {
	return os.Getenv(sp.EnvHostFD) != "" || os.Getenv(sp.EnvHostAddr) != ""
}

// Plugin serves one library to the viewer.
type Plugin struct {
	cfg     config.Config
	version string
	logger  *slog.Logger

	opened chan struct{} // closed once lib is set
	lib    *app.App

	scene *scene

	mu      sync.Mutex
	openErr error
	webErr  error
	editing []int64 // the items the user chose to edit in the panel
}

// Run serves the library in cfg to the host that started this process, until
// the host hangs up or ctx ends.
func Run(ctx context.Context, cfg config.Config, version string, logger *slog.Logger) error {
	conn, err := sp.OpenHostTransport()
	if err != nil {
		return err
	}
	return serve(ctx, conn, cfg, version, logger)
}

func serve(ctx context.Context, conn net.Conn, cfg config.Config, version string, logger *slog.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()

	p := &Plugin{cfg: cfg, version: version, logger: logger, opened: make(chan struct{}), scene: newScene(ctx, cfg.MediaDir, logger)}
	var opening sync.WaitGroup
	opening.Go(func() { p.open(ctx) })

	err := p.register(ctx).RunOverConn(conn)
	if ctx.Err() != nil {
		err = nil // the connection was closed on purpose
	}
	cancel()
	opening.Wait()
	if p.lib != nil {
		closeCtx, done := context.WithTimeout(context.Background(), closeGrace)
		defer done()
		err = errors.Join(err, p.scene.close(), p.lib.Close(closeCtx))
	}
	return err
}

// register describes the plugin to the SDK. Work that outlives a request, such
// as following the library, ends with ctx.
func (p *Plugin) register(ctx context.Context) *sp.Plugin {
	plug := sp.New(sp.WithID(id), sp.WithAlias(id), sp.WithVersion(p.version), sp.WithCapabilities("http"))
	plug.HandleSource("library", "Sift library", p.ingest(ctx))
	plug.HandleSourceSchema(p.sourceSchema)
	plug.HandleSourceValidate(p.sourceValidate)
	plug.HandleMediaResolveStream(p.resolveStream)
	plug.HandleLayout(layoutID, "sift", p.arrange)
	plug.HandleMethod("http.handle", p.handleHTTP)
	plug.HandleHealth(p.health)
	for _, action := range p.actions() {
		plug.HandleAction(action.ActionDescriptor, action.run)
	}
	return plug
}

// open opens the library, waiting for another sift to let go of it, then
// serves the web UI.
func (p *Plugin) open(ctx context.Context) {
	for {
		lib, err := app.Open(ctx, p.cfg, p.version, p.logger)
		if err == nil {
			p.lib = lib
			close(p.opened)
			go func() {
				if err := lib.ServeWeb(); err != nil {
					p.logger.Error("web UI is unavailable", "err", err)
					p.mu.Lock()
					p.webErr = err
					p.mu.Unlock()
				}
			}()
			return
		}
		p.mu.Lock()
		if p.openErr == nil || p.openErr.Error() != err.Error() {
			p.logger.Error("library is unavailable; trying again until it opens", "err", err)
		}
		p.openErr = err
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(openRetry):
		}
	}
}

// library returns the open library, or why it cannot be used.
func (p *Plugin) library(ctx context.Context) (*app.App, error) {
	select {
	case <-p.opened:
		return p.lib, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(openPatience):
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case errors.Is(p.openErr, store.ErrInUse):
		return nil, errInUse
	case p.openErr != nil:
		return nil, p.openErr
	default:
		return nil, errors.New("the library is still opening; try again")
	}
}

// webError returns why the web UI is not running, or nil.
func (p *Plugin) webError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.webErr
}

// health stays OK while the library is unavailable, since restarting the
// plugin would not help.
func (p *Plugin) health(context.Context, *sp.Context) (*sp.PluginHealthResult, error) {
	result := &sp.PluginHealthResult{OK: true}
	select {
	case <-p.opened:
	default:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.openErr != nil {
			result.Message = new(p.openErr.Error())
		}
	}
	return result, nil
}
