package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

const patience = 10 * time.Second

// fakeHost speaks the viewer host's side of the protocol to a plugin.
type fakeHost struct {
	t       *testing.T
	conn    net.Conn
	batches chan sp.SourceItemsBatchParams

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan sp.RPCResponse
}

// startPlugin runs a plugin on cfg's library, connected to a fake host.
func startPlugin(t *testing.T, cfg config.Config) *fakeHost {
	t.Helper()
	hostSide, pluginSide := net.Pipe()
	h := &fakeHost{t: t, conn: hostSide, batches: make(chan sp.SourceItemsBatchParams, 64), waiting: make(map[uint64]chan sp.RPCResponse)}
	stopped := make(chan error, 1)
	go func() {
		stopped <- serve(t.Context(), pluginSide, cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	go h.read()
	t.Cleanup(func() {
		_ = hostSide.Close()
		select {
		case <-stopped:
		case <-time.After(patience):
			t.Error("plugin did not stop when the host hung up")
		}
	})
	return h
}

func (h *fakeHost) read() {
	for {
		frame, err := sp.ReadFrame(h.conn, sp.DefaultMemoryBudget())
		if err != nil {
			return
		}
		var message struct {
			ID     *uint64         `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *sp.RPCError    `json:"error"`
		}
		err = json.Unmarshal(frame.Payload, &message)
		frame.Release()
		if err != nil {
			h.t.Errorf("plugin sent bad JSON: %v", err)
			return
		}
		switch {
		case message.Method == sp.MethodSourceItems:
			var batch sp.SourceItemsBatchParams
			if err := json.Unmarshal(message.Params, &batch); err != nil {
				h.t.Errorf("bad batch: %v", err)
			}
			h.batches <- batch
			h.notify(sp.MethodSourceCredit, map[string]any{"ingest_id": batch.IngestID, "credits": 1})
		case message.ID != nil && message.Method == "":
			h.mu.Lock()
			reply := h.waiting[*message.ID]
			h.mu.Unlock()
			reply <- sp.RPCResponse{Result: message.Result, Error: message.Error}
		}
	}
}

func (h *fakeHost) notify(method string, params any) {
	note, err := sp.NewRPCNotification(method, params)
	if err != nil {
		h.t.Error(err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = sp.WriteJSONRPC(h.conn, note)
}

// call makes a request and decodes its result into out.
func (h *fakeHost) call(method string, params, out any) error {
	h.t.Helper()
	reply := make(chan sp.RPCResponse, 1)
	h.mu.Lock()
	h.next++
	request, err := sp.NewRPCRequest(h.next, method, params)
	if err != nil {
		h.t.Fatal(err)
	}
	h.waiting[h.next] = reply
	err = sp.WriteJSONRPC(h.conn, request)
	h.mu.Unlock()
	if err != nil {
		h.t.Fatal(err)
	}
	select {
	case response := <-reply:
		if response.Error != nil {
			return response.Error
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(response.Result, out)
	case <-time.After(patience):
		h.t.Fatalf("%s: no answer", method)
		return nil
	}
}

func (h *fakeHost) batch() sp.SourceItemsBatchParams {
	h.t.Helper()
	select {
	case batch := <-h.batches:
		return batch
	case <-time.After(patience):
		h.t.Fatal("no update from the source")
		return sp.SourceItemsBatchParams{}
	}
}

func (h *fakeHost) ingest(ingestID uint64, settings map[string]any) error {
	h.t.Helper()
	return h.call(sp.MethodSourceIngest, sp.SourceIngestParams{
		IngestID: ingestID, CreditWindow: 4, Entries: []sp.SourceEntry{{EntryID: "e", Config: settings}},
	}, nil)
}

// act runs an action and returns its only effect.
func (h *fakeHost) act(action string, keys ...string) sp.TypedEffect {
	h.t.Helper()
	var result sp.ActionExecuteResult
	if err := h.call(sp.MethodActionExecute, sp.ActionExecuteParams{ActionID: action, JobID: "j", ItemKeys: keys}, &result); err != nil {
		h.t.Fatalf("%s: %v", action, err)
	}
	if len(result.Effects) != 1 {
		h.t.Fatalf("%s: effects = %+v, want one", action, result.Effects)
	}
	return result.Effects[0]
}

// library is a sift library on disk with one creator.
type library struct {
	t       *testing.T
	cfg     config.Config
	creator store.Creator
}

func newLibrary(t *testing.T) *library {
	t.Helper()
	dir := t.TempDir()
	l := &library{t: t, cfg: config.Config{
		Addr: "127.0.0.1:0", DBPath: filepath.Join(dir, "sift.db"), MediaDir: filepath.Join(dir, "media"),
		Workers: 1, YTDLPBin: filepath.Join(dir, "yt-dlp"), CookiesFromBrowser: "none",
	}}
	if err := media.EnsureLayout(l.cfg.MediaDir); err != nil {
		t.Fatal(err)
	}
	l.edit(func(ctx context.Context, st *store.Store) {
		var err error
		if l.creator, err = st.CreateCreator(ctx, "Alice", "", nil); err != nil {
			t.Fatal(err)
		}
	})
	return l
}

// edit changes the library before a plugin has it.
func (l *library) edit(change func(context.Context, *store.Store)) {
	l.t.Helper()
	st, err := store.Open(l.t.Context(), l.cfg.DBPath)
	if err != nil {
		l.t.Fatal(err)
	}
	change(l.t.Context(), st)
	if err := st.Close(); err != nil {
		l.t.Fatal(err)
	}
}

func (l *library) image(rel string) string {
	l.t.Helper()
	path := filepath.Join(l.cfg.MediaDir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		l.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		l.t.Fatal(err)
	}
	return path
}

func (l *library) add(ctx context.Context, st *store.Store, in store.UpsertItemInput) store.Item {
	l.t.Helper()
	in.CreatorID, in.Platform = l.creator.ID, store.PlatformTwitter
	in.CanonicalURL = in.SourceURL
	item, created, err := st.InsertPendingItem(ctx, in)
	if err != nil || !created {
		l.t.Fatalf("insert %s: created=%v err=%v", in.SourceItemID, created, err)
	}
	return item
}

func approve(t *testing.T, ctx context.Context, st *store.Store, item store.Item, path string) {
	t.Helper()
	if err := st.MarkItemApproved(ctx, item.ID, path, path, 4, 3, 0, 10, "image/png", "", "", nil, false); err != nil {
		t.Fatal(err)
	}
}

func TestReviewFromViewer(t *testing.T) {
	l := newLibrary(t)
	saved := l.image("library/saved.png")
	l.image("staging/new.png")
	thumb := l.image("thumbs/clip.png")
	var savedItem, goneItem, newItem, clipItem store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		savedItem = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "saved", SourceURL: "https://example.test/saved", Title: "Saved", MediaType: store.MediaImage, PublishedAt: "2026-11-01T00:00:00Z"})
		approve(t, ctx, st, savedItem, "library/saved.png")
		goneItem = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "gone", SourceURL: "https://example.test/gone", MediaType: store.MediaImage})
		approve(t, ctx, st, goneItem, "library/gone.png")
		newItem = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "new", SourceURL: "https://example.test/new", Title: "New", MediaType: store.MediaImage, StagedPath: "staging/new.png", ThumbPath: "staging/new.png"})
		clipItem = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", Title: "Clip", MediaType: store.MediaVideo, ThumbPath: "thumbs/clip.png", DurationSeconds: 12})
	})
	h := startPlugin(t, l.cfg)
	settings := map[string]any{settingPath: l.cfg.MediaDir}

	if err := h.ingest(1, settings); err != nil {
		t.Fatal(err)
	}
	first := h.batch()
	if !first.Complete || first.Seq != 1 || len(first.Items) != 3 || len(first.Warnings) != 1 {
		t.Fatalf("first update = complete %v, seq %d, %d items, warnings %q", first.Complete, first.Seq, len(first.Items), first.Warnings)
	}
	items := make(map[string]sp.SourceItem)
	for _, item := range first.Items {
		items[item.ItemKey] = item
	}
	savedKey, newKey, clipKey := itemKey(id, savedItem.ID), itemKey(id, newItem.ID), itemKey(id, clipItem.ID)
	if got := items[savedKey]; got.Representations[0].Access.Path != saved || slices.Contains(got.Caps, capQueued) ||
		got.Facets["sift.status"] != "Library" || got.Facets["sift.creator"] != "Alice" || got.Facets["std.created_at"] != 1793491200.0 {
		t.Errorf("approved item = %+v", got)
	}
	if got := items[newKey]; !slices.Contains(got.Caps, capQueued) || got.PrimaryKind != "image" {
		t.Errorf("queued image = %+v", got)
	}
	if got := items[clipKey]; len(got.Representations) != 2 || got.Representations[0].Access.Kind != "plugin_stream" ||
		got.Representations[1].Role != "thumbnail" || got.Representations[1].Access.Path != thumb {
		t.Errorf("queued video = %+v", got)
	}

	// Approving moves the staged file and shows up without a reload.
	if toast := h.act("approve", newKey); toast.IsError || toast.Message != "sift: 1 approved" {
		t.Errorf("approve = %+v", toast)
	}
	update := h.batch()
	if update.Seq != 2 || update.Complete || len(update.Items) != 1 || update.Items[0].ItemKey != newKey || update.Items[0].Facets["sift.status"] != "Library" {
		t.Errorf("update after approving = %+v", update)
	}

	// Rejecting removes a queued item but never one already in the library.
	if toast := h.act("reject_selected", clipKey, savedKey); toast.Message != "sift: 1 rejected, 1 already decided" {
		t.Errorf("reject = %+v", toast)
	}
	if update := h.batch(); len(update.Items) != 0 || !slices.Equal(update.Removals, []string{clipKey}) {
		t.Errorf("update after rejecting = %+v", update)
	}
	if _, err := os.Stat(saved); err != nil {
		t.Errorf("rejecting a selection touched the library: %v", err)
	}
	if _, err := os.Stat(thumb); !os.IsNotExist(err) {
		t.Errorf("rejected thumbnail still exists: %v", err)
	}

	if link := h.act("open_page", savedKey); link.URL != "https://example.test/saved" {
		t.Errorf("open_page = %+v", link)
	}
	if link := h.act("open_item", savedKey); !strings.HasSuffix(link.URL, "/library/"+strings.TrimPrefix(savedKey, "sift:")) {
		t.Errorf("open_item = %+v", link)
	}
}

// An approval that comes while another decision on the item still runs must not
// claim to have approved it.
func TestApproveDuringAnotherDecision(t *testing.T) {
	l := newLibrary(t)
	gate := filepath.Join(t.TempDir(), "gate")
	l.cfg.FFprobeBin = gate + ".sh"
	script := "#!/bin/sh\nwhile [ ! -e '" + gate + "' ]; do sleep 0.02; done\n"
	if err := os.WriteFile(l.cfg.FFprobeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.cfg.MediaDir, "staging", "clip.mp4"), []byte("clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	var clip store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		clip = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", MediaType: store.MediaVideo, StagedPath: "staging/clip.mp4"})
	})
	h := startPlugin(t, l.cfg)
	if err := h.ingest(1, map[string]any{settingPath: l.cfg.MediaDir}); err != nil {
		t.Fatal(err)
	}

	// One of the two gets to approve the item and waits at the gate.
	messages := make(chan string, 2)
	for range 2 {
		go func() {
			var message string
			defer func() { messages <- message }()
			message = h.act("approve", itemKey(id, clip.ID)).Message
		}()
	}
	if message := <-messages; message != "sift: 1 already decided" {
		t.Errorf("approval during another = %q", message)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if message := <-messages; message != "sift: 1 approved" {
		t.Errorf("the other approval = %q", message)
	}
}

func TestSourceSettings(t *testing.T) {
	l := newLibrary(t)
	l.image("library/saved.png")
	l.image("staging/new.png")
	l.edit(func(ctx context.Context, st *store.Store) {
		approve(t, ctx, st, l.add(ctx, st, store.UpsertItemInput{SourceItemID: "saved", SourceURL: "https://example.test/saved", MediaType: store.MediaImage}), "library/saved.png")
		l.add(ctx, st, store.UpsertItemInput{SourceItemID: "new", SourceURL: "https://example.test/new", MediaType: store.MediaImage, StagedPath: "staging/new.png"})
	})
	h := startPlugin(t, l.cfg)

	var schema sp.SourceSchema
	if err := h.call(sp.MethodSourceSchema, map[string]any{}, &schema); err != nil {
		t.Fatal(err)
	}
	if widget := schema.Widgets[0].(map[string]any); widget["id"] != settingPath || widget["value"] != l.cfg.MediaDir {
		t.Errorf("folder setting = %+v", widget)
	}
	for folder, want := range map[string]bool{l.cfg.MediaDir: true, l.cfg.MediaDir + "/": true, filepath.Dir(l.cfg.MediaDir): false, "": false} {
		var result sp.SourceValidateResult
		if err := h.call(sp.MethodSourceValidate, sp.SourceValidateParams{Config: map[string]any{settingPath: folder}}, &result); err != nil {
			t.Fatal(err)
		}
		if result.Valid != want {
			t.Errorf("folder %q valid = %v, want %v", folder, result.Valid, want)
		}
	}
	if err := h.ingest(1, map[string]any{settingPath: "/elsewhere"}); err == nil || !strings.Contains(err.Error(), l.cfg.MediaDir) {
		t.Errorf("ingest of another folder: %v", err)
	}
	if err := h.ingest(2, map[string]any{settingPath: l.cfg.MediaDir, settingQueue: false}); err != nil {
		t.Fatal(err)
	}
	if batch := h.batch(); len(batch.Items) != 1 || !batch.Complete {
		t.Errorf("without the queue: %d items, complete %v", len(batch.Items), batch.Complete)
	}
}

func TestQueuedVideoPlaysFromItsSite(t *testing.T) {
	l := newLibrary(t)
	args := filepath.Join(t.TempDir(), "args")
	script := `#!/bin/sh
printf '%s\n' "$@" > '` + args + `'
printf '{"requested_formats":[{"url":"https://cdn.test/v","http_headers":{"Referer":"r"}},{"url":"https://cdn.test/a"}]}'
`
	if err := os.WriteFile(l.cfg.YTDLPBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var clip store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		clip = l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", MediaType: store.MediaVideo})
	})
	h := startPlugin(t, l.cfg)

	var stream sp.MediaStream
	if err := h.call(sp.MethodMediaResolveStream, sp.MediaResolveStreamParams{ItemKey: itemKey(id, clip.ID)}, &stream); err != nil {
		t.Fatal(err)
	}
	if stream.Video.URL != "https://cdn.test/v" || !slices.Equal(stream.Video.HTTPHeaders, [][2]string{{"Referer", "r"}}) ||
		stream.Audio == nil || stream.Audio.URL != "https://cdn.test/a" {
		t.Errorf("stream = %+v", stream)
	}
	if got, err := os.ReadFile(args); err != nil || !strings.HasSuffix(string(got), "https://example.test/clip\n") {
		t.Errorf("yt-dlp arguments = %q, %v", got, err)
	}
}

func TestPanelRoutes(t *testing.T) {
	l := newLibrary(t)
	l.edit(func(ctx context.Context, st *store.Store) {
		l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", MediaType: store.MediaVideo})
		// Turned off, so its error is of no interest.
		src, err := st.CreateSource(ctx, store.Source{CreatorID: l.creator.ID, Platform: store.PlatformTwitter, Label: "@off", InputURL: "https://x.com/off"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkSourcePulled(ctx, src.ID, "login required"); err != nil {
			t.Fatal(err)
		}
	})
	h := startPlugin(t, l.cfg)

	request := func(method, path string) (status int, value map[string]any) {
		t.Helper()
		var reply struct {
			Status int
			Body   struct{ Value map[string]any }
		}
		if err := h.call("http.handle", map[string]any{"method": method, "path": path}, &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Status, reply.Body.Value
	}
	if status, value := request("GET", "/sift/status"); status != 200 || value["waiting"] != 1.0 || value["jobs"] != 0.0 {
		t.Errorf("status = %d %v", status, value)
	}
	if status, value := request("POST", "/sift/pull"); status != 200 || !strings.HasPrefix(value["message"].(string), "Nothing to pull") {
		t.Errorf("pull = %d %v", status, value)
	}
	if status, _ := request("POST", "/sift/status"); status != 404 {
		t.Errorf("unknown route = %d", status)
	}
}

func TestPullErrorsInPanel(t *testing.T) {
	broken := store.Source{ID: 1, CreatorName: "Alice", Label: "@alice", LastError: "login required"}
	other := store.Source{ID: 2, CreatorName: "Bob", Label: "@bob", LastError: "timed out"}
	fine := store.Source{ID: 3, CreatorName: "Cleo", Label: "@cleo"}
	pulling := []store.Job{{Kind: store.JobKindPull, SourceID: 1}}
	for _, c := range []struct {
		sources []store.Source
		jobs    []store.Job
		want    string
	}{
		{[]store.Source{fine}, nil, ""},
		{[]store.Source{broken, fine}, nil, "The last pull of Alice @alice had errors. Open sift for details."},
		{[]store.Source{broken, fine}, pulling, ""},
		{[]store.Source{broken, other, fine}, nil, "The last pulls of 2 sources had errors. Open sift for details."},
	} {
		if got := pullErrors(c.sources, c.jobs); got != c.want {
			t.Errorf("pullErrors(%d sources, %d jobs) = %q, want %q", len(c.sources), len(c.jobs), got, c.want)
		}
	}
}

func TestLibraryOpenElsewhere(t *testing.T) {
	l := newLibrary(t)
	lock, err := store.Lock(l.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	h := startPlugin(t, l.cfg)
	settings := map[string]any{settingPath: l.cfg.MediaDir}
	answered := make(chan error, 1)
	go func() { answered <- h.ingest(1, settings) }()
	waiting := h.batch()
	if waiting.Complete || waiting.ProgressMessage == nil || !strings.Contains(*waiting.ProgressMessage, "another sift") {
		t.Fatalf("while another sift has the library: %+v", waiting)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if batch := h.batch(); !batch.Complete || batch.Seq <= waiting.Seq {
		t.Errorf("after the other sift closed: %+v", batch)
	}
	if err := <-answered; err != nil {
		t.Error(err)
	}
}

// TestManifest keeps spatial-plugin.toml in step with the code and the version.
func TestManifest(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	manifest := read("spatial-plugin.toml")
	setting := func(name string) string {
		return regexp.MustCompile(`(?m)^` + name + `\s*=\s*(\S+)$`).FindStringSubmatch(read("config.mk"))[1]
	}
	if version := setting("VERSION"); !strings.Contains(manifest, "\nversion = \""+version+"\"\n") {
		t.Errorf("manifest version is not %s", version)
	}
	if digest := sha256.Sum256([]byte(read("panel/panel.wasm"))); !strings.Contains(manifest, hex.EncodeToString(digest[:])) {
		t.Error(`the manifest does not match panel/panel.wasm: run "make panel"`)
	}
	if revision := setting("VIEWER_REV"); !strings.Contains(read("panel/Cargo.toml"), `rev = "`+revision+`"`) {
		t.Errorf("panel/Cargo.toml does not use viewer revision %s", revision)
	}
	var declared, handled []string
	for _, match := range regexp.MustCompile(`\[\[actions\]\]\nid = "(\w+)"\nlabel = "([^"]+)"`).FindAllStringSubmatch(manifest, -1) {
		declared = append(declared, match[1]+" "+match[2])
	}
	for _, action := range new(Plugin).actions() {
		handled = append(handled, action.ID+" "+action.Label)
	}
	if !slices.Equal(declared, handled) {
		t.Errorf("manifest actions = %q, code has %q", declared, handled)
	}
}
