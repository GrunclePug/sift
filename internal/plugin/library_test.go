package plugin

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/store"
)

// editItems does what the panel's Edit button does with these items selected.
func (h *fakeHost) editItems(keys ...string) {
	h.t.Helper()
	var result sp.ActionExecuteResult
	if err := h.call(sp.MethodActionExecute, sp.ActionExecuteParams{ActionID: "edit_selected", JobID: "j", ItemKeys: keys}, &result); err != nil {
		h.t.Fatal(err)
	}
	if result.Effects == nil || len(result.Effects) > 0 {
		h.t.Errorf("edit_selected: effects = %#v, want an empty list", result.Effects)
	}
}

func TestManageLibrary(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	saved, other := l.image("library/saved.png"), l.image("library/other.png")
	var savedItem, otherItem, queued store.Item
	l.edit(func(ctx context.Context, st *store.Store) {
		add := func(name string) store.Item {
			return l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://example.test/" + name, Title: "The " + name, MediaType: store.MediaImage})
		}
		savedItem, otherItem, queued = add("saved"), add("other"), add("queued")
		approve(t, ctx, st, savedItem, "library/saved.png")
		approve(t, ctx, st, otherItem, "library/other.png")
	})
	h := startPlugin(t, l.cfg)
	savedKey, otherKey, queuedKey := itemKey(id, savedItem.ID), itemKey(id, otherItem.ID), itemKey(id, queued.ID)

	h.expect(pageItems, "", nil, pageLibrary, "No categories yet")
	h.refuse(pageLibrary, "add-category", form{"name": " "}, "name is required")
	h.expect(pageLibrary, "add-category", form{"name": "Clips"}, pageLibrary, "Clips")
	h.expect(pageLibrary, "add-category", form{"name": "Art"}, pageLibrary, "Art")
	h.refuse(pageLibrary, "add-category", form{"name": "art"}, "already a category with this name")
	h.refuse("category/1", "rename-category/1", form{"name": "Art"}, "already a category with this name")
	h.expect("category/1", "rename-category/1", form{"name": "Short clips"}, pageLibrary, "Short clips")

	// Turning a category on gives it to all, also when some have it already.
	h.editItems(savedKey)
	page := h.expect(pageItems, "", nil, pageItems, "The saved")
	if more := h.press(pageItems+"/1", "", nil); page.Form != "items 1" || more.Form != page.Form {
		t.Errorf("the pages about an item have the forms %q and %q", page.Form, more.Form)
	}
	for _, want := range []string{"Alice, in the library", "Twitter / X", "4x3"} {
		if !strings.Contains(says(page), strings.ReplaceAll(want, " / ", "/")) {
			t.Errorf("the page of an item lacks %q:\n%s", want, says(page))
		}
	}
	h.expect(pageItems, "categorize/1/1", nil, pageItems, "Short clips on")
	h.editItems(savedKey, queuedKey, otherKey, rejectedKey(id, 1))
	h.expect(pageItems, "", nil, pageItems, "2 in the library, 1 waiting for review")
	h.expect(pageItems, "", nil, pageItems, "Short clips (1)")
	h.expect(pageItems, "categorize/1/1", nil, pageItems, "Short clips on")
	h.expect(pageItems, "categorize/2/1", nil, pageItems, "Art on")
	h.expect(pageItems, "categorize/2/0", nil, pageItems, "Art \n")
	h.expect(pageLibrary, "", nil, pageLibrary, "2 in the library")

	// New items of a creator start with their categories.
	h.expect("defaults/1", "default-category/1/2/1", nil, "defaults/1", "Art on")
	h.expect("edit/1", "edit-creator/1", form{"name": "Alicia"}, "creator/1", "Alicia")
	h.expect("defaults/1", "default-category/1/1/1", nil, "defaults/1", "Art on")
	h.expect("defaults/1", "default-category/1/2/0", nil, "defaults/1", "Short clips on")

	// Deleting takes the files of what is in the library and nothing else, and
	// only while that is what the page showed.
	h.editItems(savedKey, queuedKey)
	one := h.seen(h.press(pageItems, "", nil))
	h.editItems(savedKey, queuedKey, otherKey)
	h.refuse(pageItems, "delete-items", one, "other items now")
	h.editItems(savedKey, queuedKey)
	one["remember"] = "1"
	if view := h.expect(pageItems, "delete-items", one, pageLibrary, ""); view.Notice != "Deleted 1 item" {
		t.Errorf("notice = %q", view.Notice)
	}
	h.expect(pageItems, "", nil, pageItems, "The queued")
	h.editItems(otherKey)
	h.expect(pageItems, "delete-items", h.seen(h.press(pageItems, "", nil)), pageLibrary, "")
	for _, path := range []string{saved, other} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	rejected := says(h.expect("rejected-kind/0/twitter/image", "", nil, "rejected-kind/0/twitter/image", ""))
	if !strings.Contains(rejected, "1 rejected item \n") {
		t.Errorf("rejected after deleting one to skip and one to find again:\n%s", rejected)
	}

	h.expect("category/1", "delete-category/1", nil, pageLibrary, "Art")
	h.refuse(pageLibrary, "delete-category/1", nil, "gone by now")
	h.expect("defaults/1", "default-category/1/1/1", nil, "defaults/1", "Categories of Alicia")
	err := h.call(sp.MethodActionExecute, sp.ActionExecuteParams{ActionID: "edit_selected", JobID: "j", ItemKeys: []string{rejectedKey(id, 1)}}, nil)
	if err == nil || !strings.Contains(err.Error(), "select items") {
		t.Errorf("editing a rejected item: %v", err)
	}
}

func TestApproveByKind(t *testing.T) {
	t.Parallel()
	l := newLibrary(t)
	l.edit(func(ctx context.Context, st *store.Store) {
		var pair []int64
		for _, name := range []string{"a", "b", "c", "d"} {
			// Different ones, so that sift finds no other pairs itself.
			if err := os.WriteFile(filepath.Join(l.cfg.MediaDir, "staging", name+".png"), []byte("\x00"+name), 0o644); err != nil {
				t.Fatal(err)
			}
			item := l.add(ctx, st, store.UpsertItemInput{SourceItemID: name, SourceURL: "https://example.test/" + name, MediaType: store.MediaImage, StagedPath: "staging/" + name + ".png"})
			pair = append(pair, item.ID)
		}
		if _, err := st.UpsertDuplicatePair(ctx, pair[2], pair[3], 0, 100, "Same picture", store.DupMatchExact); err != nil {
			t.Fatal(err)
		}
		clip := l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", MediaType: store.MediaVideo})
		if err := st.MarkItemFailed(ctx, clip.ID, "gone"); err != nil {
			t.Fatal(err)
		}
	})
	h := startPlugin(t, l.cfg)
	h.expect(pageKinds+"/failed", "", nil, pageKinds+"/failed", "X Videos (1)")
	page := h.expect(pageKinds, "", nil, pageKinds, "Failed downloads")
	images, ok := find(page, "X Images (2)")
	if !ok || images.Do != "approve-kind/pending/twitter/image" || images.Name != "twitter/image" || images.Value != "1 2" || images.Confirm != "Approve 2 items?" {
		t.Fatalf("the images are not offered without their copies:\n%s", says(page))
	}
	// Only what the page was about counts, and only while it may be approved.
	if view := h.press(pageKinds, images.Do, form{"twitter/image": "1 3"}); view.Notice != "Approved 1 of 2 items" || !strings.Contains(says(view), "X Images (1)") {
		t.Errorf("after approving one and a copy: %q\n%s", view.Notice, says(view))
	}
	if view := h.press(pageKinds, images.Do, form{"twitter/image": "2"}); view.Notice != "Approved 1 item" || strings.Contains(says(view), "Images") {
		t.Errorf("after approving the rest: %q\n%s", view.Notice, says(view))
	}
	h.expect(pageReview, "", nil, pageReview, "Library 2")
}

func TestJobsInPanel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		job          store.Job
		name, status string
	}{
		{store.Job{Kind: store.JobKindPull, CreatorName: "Alice", SourceID: 1, Status: store.JobRunning}, "Pull: Alice", "running info"},
		{store.Job{Kind: store.JobKindPull, CreatorName: "Alice", Status: store.JobCompleted, ErrorMessage: "login required"}, "Link: Alice", "incomplete warning"},
		{store.Job{Kind: store.JobKindDownload, ItemTitle: "a\n" + strings.Repeat("a", 99), Status: store.JobFailed}, "Download: a " + strings.Repeat("a", 19) + "…", "failed error"},
		{store.Job{Kind: store.JobKindIndex, Status: store.JobCompleted}, "Look for duplicates", "done "},
		{store.Job{Kind: store.JobKindDownload, ItemTitle: strings.Repeat("字", 12), Status: store.JobQueued}, "Download: " + strings.Repeat("字", 10) + "…", "queued "},
	} {
		status := jobStatus(c.job, "")
		if name, got := jobName(c.job), status.Text+" "+status.Tone; name != c.name || got != c.status {
			t.Errorf("%+v is %q, %q; want %q, %q", c.job, name, got, c.name, c.status)
		}
	}

	l := newLibrary(t)
	l.edit(func(ctx context.Context, st *store.Store) {
		item := l.add(ctx, st, store.UpsertItemInput{SourceItemID: "clip", SourceURL: "https://example.test/clip", Title: "Clip", MediaType: store.MediaVideo})
		job, err := st.CreateJob(ctx, store.JobKindDownload, l.creator.ID, 0, item.ID, "Download Clip")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.FinishJob(ctx, job, store.JobFailed, 0, 0, 0, "Download failed", "HTTP Error 403"); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkItemFailed(ctx, item.ID, "HTTP Error 403"); err != nil {
			t.Fatal(err)
		}
	})
	h := startPlugin(t, l.cfg)
	jobs := flat(h.expect(pageJobs, "", nil, pageJobs, "Download: Clip").Widgets)
	if !slices.ContainsFunc(jobs, func(w widget) bool {
		return w.Tone == "error" && strings.HasPrefix(w.Text, "yt-dlp is missing")
	}) {
		t.Errorf("a missing tool is not reported: %+v", jobs)
	}
	h.expect("job/1", "", nil, "job/1", "HTTP Error 403")
	h.expect("job/1", "", nil, "job/1", "Approve it to try once more")
	h.expect("job/9", "", nil, pageJobs, "Download: Clip")
}
