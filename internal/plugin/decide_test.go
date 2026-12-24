package plugin

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/store"
)

// arranged checks that the slots of an arrangement hold one group each, and
// returns the slot of every item and the group it is in.
func arranged(t *testing.T, points []sp.LayoutPointOutput) (slots map[uint64][3]uint32, groups map[uint64]string) {
	t.Helper()
	slots, groups = make(map[uint64][3]uint32), make(map[uint64]string)
	holds := make(map[[3]uint32]string)
	for _, point := range points {
		slots[point.ItemID], groups[point.ItemID] = point.Group.Index, point.Group.Key
		if other, ok := holds[point.Group.Index]; ok && other != point.Group.Key {
			t.Errorf("%q and %q are both at %v", other, point.Group.Key, point.Group.Index)
		}
		holds[point.Group.Index] = point.Group.Key
	}
	return slots, groups
}

func TestArrangement(t *testing.T) {
	saved := func(id uint64, creator, kind string) placed {
		return placed{id: id, status: statusLibrary, creator: creator, kind: kind}
	}
	library := []placed{
		saved(1, "Alice", "YouTube Short"), saved(2, "Alice", "YouTube Short"), saved(3, "Alice", "Instagram Image"),
		saved(4, "Bob", "YouTube Short"), {id: 5},
	}
	queue := []placed{
		{id: 10, status: "Waiting for review", creator: "Alice", kind: "YouTube Short"},
		{id: 11, status: "Download failed", creator: "Alice", kind: "YouTube Short"},
	}
	downloading := placed{id: 12, status: statusDownloading, creator: "Alice", kind: "YouTube Short"}

	points := arrangement(slices.Concat(library, queue, []placed{downloading}))
	slots, groups := arranged(t, points)
	if len(slots) != 8 {
		t.Fatalf("%d of 8 items have a place", len(slots))
	}
	if groups[1] != groups[2] || len(slices.Compact(slices.Sorted(maps.Values(groups)))) != 7 {
		t.Errorf("folders = %v, want one for each creator and kind, and none for the queue", groups)
	}
	if slots[10][1] != slots[11][1] || slots[10][0]+1 != slots[11][0] || slots[10][2] != slots[11][2]+1 {
		t.Errorf("queued items at %v and %v are not side by side", slots[10], slots[11])
	}
	for _, id := range []uint64{1, 2, 3, 4, 5, 12} {
		if at := slots[id]; at[1] >= slots[10][1] || at[0] <= slots[11][0] || at[2] <= slots[10][2] {
			t.Errorf("item %d at %v is not below the queue at %v, or would move it when its folder opens", id, at, slots[10])
		}
	}

	// What the panel wants to see takes the place of the queue, in its order.
	front := slices.Clone(library)
	for id := range uint64(24) {
		front = append(front, placed{id: 100 + id, place: strconv.Itoa(24 - int(id)), status: statusRejected, creator: "Alice"})
	}
	points, look := arrangement(slices.Concat(front, queue)), wallLook(24)
	slots, groups = arranged(t, points)
	if groups[10] == groups[11] || !strings.Contains(groups[10], "YouTube Short") || slots[10][1] >= slots[100][1] {
		t.Errorf("the queue is still in front: %v in %q", slots[10], groups[10])
	}
	first, last := slots[123], slots[100]
	if first[0] > last[0] || first[1] <= last[1] || slots[122][1] != first[1] || slots[122][0] != first[0]+1 {
		t.Errorf("the wall goes from %v over %v to %v", first, slots[122], last)
	}
	middle := [3]float32{look[0], float32(first[1]) - look[1], look[2]}
	for axis := range 3 {
		if want := (float32(first[axis]) + float32(last[axis])) / 2; middle[axis] != want {
			t.Errorf("the middle of the wall is %v, want %v on axis %d", middle, want, axis)
		}
	}
	if rows := float32(first[1]-last[1]) + 1; look[3] < rows/2 {
		t.Errorf("a view %v around the middle cuts off some of %v rows", look[3], rows)
	}

	if points := arrangement(nil); len(points) != 0 {
		t.Errorf("an empty scene has %d points", len(points))
	}
}

// column is a facet as the host sends it.
func column(key string, values ...string) sp.FacetColumn {
	out := sp.FacetColumn{Encoding: "categorical_inline", Key: key, NullCode: 1 << 30, Len: len(values)}
	for i, value := range values {
		out.Dict = append(out.Dict, value)
		out.Codes = append(out.Codes, uint32(i))
	}
	return out
}

// nextItems returns the items of an update by key.
func (h *fakeHost) nextItems() map[string]sp.SourceItem {
	h.t.Helper()
	items := make(map[string]sp.SourceItem)
	for _, item := range h.batch().Items {
		items[item.ItemKey] = item
	}
	return items
}

func find(view panelView, text string) (widget, bool) {
	for _, w := range flat(view.Widgets) {
		if w.Text == text {
			return w, true
		}
	}
	return widget{}, false
}

func TestDuplicatesInViewer(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	var items []store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		for i := range 4 {
			name := fmt.Sprintf("library/%d.png", i)
			// Different ones, so that sift finds no other pairs itself.
			if err := os.MkdirAll(filepath.Join(l.cfg.MediaDir, "library"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(l.cfg.MediaDir, name), []byte(name), 0o644); err != nil {
				t.Fatal(err)
			}
			item := l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://example.test/" + name, Title: name, MediaType: store.MediaImage})
			approve(t, ctx, st, item, name)
			items = append(items, item)
		}
		for _, pair := range [][2]int{{0, 1}, {2, 3}} {
			if _, err := st.UpsertDuplicatePair(ctx, items[pair[0]].ID, items[pair[1]].ID, 0, 100, "Same picture", store.DupMatchExact); err != nil {
				t.Fatal(err)
			}
		}
	})
	h := startPlugin(t, l.cfg)
	if err := h.ingest(1, map[string]any{settingPath: l.cfg.MediaDir}); err != nil {
		t.Fatal(err)
	}
	h.batch()
	key := func(i int) string { return itemKey(id, items[i].ID) }

	page := h.press(pageDuplicates, "", nil)
	if text := says(page); page.Page != "duplicates/1" || !strings.Contains(text, "Duplicates 2") || !strings.Contains(text, "1 of 2") || !strings.Contains(text, "library/0.png") {
		t.Fatalf("%s:\n%s", page.Page, text)
	}
	if update := h.nextItems(); len(update) != 2 || update[key(0)].Facets[facetPlace] != "1" || update[key(1)].Facets[facetPlace] != "2" {
		t.Errorf("the copies are not in front: %+v", update)
	}

	// The layout tells the panel where they are.
	var layout sp.LayoutProjectResult
	err := h.call(sp.MethodLayoutProject, sp.LayoutProjectParams{
		LayoutID: layoutID, ItemIDs: []uint64{7, 8, 9}, Limit: 2,
		FacetColumns: []sp.FacetColumn{column(facetPlace, "1", "2"), column("sift.status", "Library", "Library", "Library")},
	}, &layout)
	if err != nil {
		t.Fatal(err)
	}
	if len(layout.Points) != 2 || layout.Error != nil || *layout.AxisLabels[1] != axisWall {
		t.Errorf("layout = %+v", layout)
	}
	slots, _ := arranged(t, layout.Points)
	look, ok := find(h.press(page.Page, "", nil), "Go to them")
	if want := float32(slots[7][0]) + 0.5; !ok || look.Value != axisWall || look.Look[0] != want {
		t.Errorf("the panel leads to %+v, want x = %v", look, want)
	}

	seen := func(view panelView) form {
		for _, w := range view.Widgets {
			if w.Name == "seen" {
				return form{"seen": w.Value}
			}
		}
		t.Fatal("the page does not say what it shows")
		return nil
	}
	if view := h.press("duplicates/1", "keep_left/1", form{"seen": "something else"}); !view.Failed || view.Page != "duplicates/1" {
		t.Errorf("deciding on an outdated page: %q on %s", view.Notice, view.Page)
	}
	second := h.press("duplicates/1", "keep_left/1", seen(page))
	if second.Failed || second.Page != "duplicates/2" || !strings.Contains(says(second), "1 of 1") {
		t.Errorf("after keeping one: %q\n%s", second.Notice, says(second))
	}
	update := h.batch()
	if !slices.Equal(update.Removals, []string{key(1)}) || len(update.Items) != 3 {
		t.Errorf("update after deciding = %+v", update)
	}
	if view := h.press("duplicates/2", "keep_both/2", seen(second)); view.Page != pageDuplicates || !strings.Contains(says(view), "No duplicates wait") {
		t.Errorf("after the last pair: %s\n%s", view.Page, says(view))
	}
	if update := h.nextItems(); len(update) != 2 || update[key(2)].Facets[facetPlace] != nil {
		t.Errorf("decided copies stay in front: %+v", update)
	}
	if _, err := os.Stat(filepath.Join(l.cfg.MediaDir, "library", "1.png")); !os.IsNotExist(err) {
		t.Errorf("the other copy is still there: %v", err)
	}
	h.expect(pageRejected, "", nil, pageRejected, "Nothing is rejected")
	copies := h.expect("rejected/copies", "", nil, "rejected/copies", "X Images")
	if kind, _ := find(copies, "X Images"); kind.Open != "rejected-kind/0/twitter/image/copies" {
		t.Errorf("the copies are on %q", kind.Open)
	}
	h.expect("rejected-kind/0/twitter/image/copies", "", nil, "rejected-kind/0/twitter/image/copies", "1 rejected item")
}

func TestCopiesInPanel(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	lost, kept, staged := l.image("library/lost.png"), l.image("library/kept.png"), l.image("staging/new.png")
	var failed store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		add := func(name, staged string) store.Item {
			return l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://example.test/" + name, MediaType: store.MediaImage, StagedPath: staged})
		}
		left, right, queued := add("lost", ""), add("kept", ""), add("new", "staging/new.png")
		approve(t, ctx, st, left, "library/lost.png")
		approve(t, ctx, st, right, "library/kept.png")
		for _, pair := range [][2]int64{{left.ID, right.ID}, {queued.ID, left.ID}, {queued.ID, right.ID}} {
			if _, err := st.UpsertDuplicatePair(ctx, pair[0], pair[1], 0, 100, "Same picture", store.DupMatchExact); err != nil {
				t.Fatal(err)
			}
		}
		failed = add("failed", "")
		if err := st.MarkItemFailed(ctx, failed.ID, "gone"); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.Remove(lost); err != nil {
		t.Fatal(err)
	}
	h := startPlugin(t, l.cfg)
	if err := h.ingest(1, map[string]any{settingPath: l.cfg.MediaDir}); err != nil {
		t.Fatal(err)
	}
	if item, ok := h.nextItems()[itemKey(id, failed.ID)]; !ok || len(item.Representations) != 0 || !slices.Contains(item.Caps, capQueued) {
		t.Errorf("an image whose download failed = %+v", item)
	}

	seen := func(view panelView) form {
		t.Helper()
		for _, w := range view.Widgets {
			if w.Name == "seen" {
				return form{"seen": w.Value}
			}
		}
		t.Fatalf("no pair on %s:\n%s", view.Page, says(view))
		return nil
	}
	page := h.expect("duplicates/1", "", nil, "duplicates/1", "Its file is missing.")
	h.refuse("duplicates/1", "keep_left/1", seen(page), "file of the copy to keep is missing")
	h.expect("all-duplicates/1", "", nil, "all-duplicates/1", "Reject the queued copies (1)")
	h.refuse("all-duplicates/1", "reject-copies", form{"seen": "1 2"}, "other copies now")
	if view := h.press("all-duplicates/1", "reject-copies", seen(h.press("all-duplicates/1", "", nil))); view.Notice != "Rejected 1 queued item" || strings.Contains(says(view), "queued copies") {
		t.Errorf("after rejecting queued copies: %q\n%s", view.Notice, says(view))
	}
	for path, there := range map[string]bool{kept: true, staged: false} {
		if _, err := os.Stat(path); os.IsNotExist(err) == there {
			t.Errorf("%s: %v, want it there: %v", path, err, there)
		}
	}
}

func TestRejectedInViewer(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	picture, err := os.ReadFile(l.image("tmp/picture.png"))
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg") // wrong on purpose
		_, _ = w.Write(picture)
	}))
	t.Cleanup(site.Close)
	l.edit(func(ctx context.Context, st *store.Store) {
		for _, name := range []string{"a", "b"} {
			item := l.add(ctx, st, store.UpsertItemInput{
				SourceItemID: name, SourceURL: "https://example.test/" + name, Title: "Post " + name, MediaType: store.MediaImage,
				RemoteMediaURL: map[string]string{"a": site.URL + "/a.png"}[name],
			})
			if _, err := st.RejectItem(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
		}
	})
	var file string
	t.Cleanup(func() { // after the plugin has stopped
		if _, err := os.Stat(filepath.Dir(file)); file != "" && !os.IsNotExist(err) {
			t.Errorf("the pictures stay after sift stops: %v", err)
		}
	})
	h := startPlugin(t, l.cfg)
	if err := h.ingest(1, map[string]any{settingPath: l.cfg.MediaDir}); err != nil {
		t.Fatal(err)
	}
	if first := h.batch(); len(first.Items) != 0 {
		t.Fatalf("rejected items are in the scene unasked: %+v", first.Items)
	}

	kinds := h.press(pageRejected, "", nil)
	kind, ok := find(kinds, "X Images")
	if !ok || kind.Open != "rejected-kind/0/twitter/image" {
		t.Fatalf("kinds of rejected items:\n%s", says(kinds))
	}
	page := h.press(kind.Open, "", nil)
	if text := says(page); !page.Busy || !strings.Contains(text, "2 rejected items") {
		t.Errorf("busy %v:\n%s", page.Busy, text)
	}

	items := make(map[string]sp.SourceItem)
	for len(items) < 2 || !strings.Contains(says(page), "1 item without a picture") {
		maps.Copy(items, h.nextItems())
		page = h.press(kind.Open, "", nil)
	}
	var with, without sp.SourceItem
	for _, item := range items {
		if !slices.Contains(item.Caps, capRejected) || slices.Contains(item.Caps, capQueued) || item.Facets["sift.status"] != statusRejected || item.Facets[facetPlace] == nil {
			t.Errorf("rejected item = %+v", item)
		}
		if *item.FaceLabel == "Post a" {
			with = item
		} else {
			without = item
		}
	}
	if len(with.Representations) != 1 || len(without.Representations) != 0 {
		t.Fatalf("pictures: %+v and %+v", with.Representations, without.Representations)
	}
	file = with.Representations[0].Access.Path
	if inside, err := filepath.Rel(l.cfg.MediaDir, file); err != nil || strings.HasPrefix(inside, "..") || filepath.Ext(file) != ".png" {
		t.Errorf("the picture is at %s", file)
	}
	if page.Busy {
		t.Error("sift is busy after the last picture")
	}

	if toast := h.act("approve", with.ItemKey); toast.Message != "sift: 1 already rejected" {
		t.Errorf("approving a rejected item: %+v", toast)
	}
	if toast := h.act("forget_selected", without.ItemKey, itemKey(id, 1)); toast.IsError || !strings.HasPrefix(toast.Message, "sift: 1 off the rejected list") || !strings.HasSuffix(toast.Message, "1 not rejected") {
		t.Errorf("forget = %+v", toast)
	}
	if update := h.batch(); !slices.Equal(update.Removals, []string{without.ItemKey}) {
		t.Errorf("update after forgetting = %+v", update)
	}
	if toast := h.act("restore", with.ItemKey); toast.Message != "sift: 1 downloading" {
		t.Errorf("restore = %+v", toast)
	}
	if toast := h.act("restore", with.ItemKey); toast.Message != "sift: 1 already restored" {
		t.Errorf("restoring twice = %+v", toast)
	}
	if view := h.press(kind.Open, "", nil); view.Page != pageRejected || !strings.Contains(says(view), "Nothing is rejected") {
		t.Errorf("after the last one: %s\n%s", view.Page, says(view))
	}
}

// TestPicturesOutliveTheirPage leaves the page and changes it while its pictures
// are on their way.
func TestPicturesOutliveTheirPage(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	picture, err := os.ReadFile(l.image("tmp/picture.png"))
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(picture)
	}))
	t.Cleanup(site.Close)
	// The posts have to be looked up for their pictures, and that takes a while.
	dir := t.TempDir()
	l.cfg.GalleryDLBin = filepath.Join(dir, "gallery-dl")
	script := fmt.Sprintf(`#!/bin/sh
for post; do :; done
echo "$post" >> '%[1]s/lookups'
while [ ! -e '%[1]s/gate' ]; do sleep 0.02; done
echo '[[3, "%[2]s/a.png", {"tweet_id": "1", "num": 1, "extension": "png"}]]'
`, dir, site.URL)
	if err := os.WriteFile(l.cfg.GalleryDLBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	lookups := func() int {
		raw, _ := os.ReadFile(filepath.Join(dir, "lookups"))
		return strings.Count(string(raw), "\n")
	}
	l.edit(func(ctx context.Context, st *store.Store) {
		for _, name := range []string{"a", "b", "c"} {
			item := l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://x.com/alice/status/" + name, MediaType: store.MediaImage})
			if _, err := st.RejectItem(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
		}
	})
	h := startPlugin(t, l.cfg)
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s:\n%s", what, says(h.press("rejected-kind/0/twitter/image", "", nil)))
			}
		}
	}
	h.press("rejected-kind/0/twitter/image", "", nil)
	wait("the posts are not looked up", func() bool { return lookups() == 3 })
	h.act("forget_selected", rejectedKey(id, 1))
	h.press("rejected-kind/0/twitter/image", "", nil)
	h.press(pageReview, "", nil)
	h.press("rejected-kind/0/twitter/image", "", nil)
	if err := os.WriteFile(filepath.Join(dir, "gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wait("the pictures do not arrive", func() bool { return !h.press("rejected-kind/0/twitter/image", "", nil).Busy })
	if text := says(h.press("rejected-kind/0/twitter/image", "", nil)); strings.Contains(text, "without a picture") || lookups() != 3 {
		t.Errorf("after %d lookups:\n%s", lookups(), text)
	}
}
