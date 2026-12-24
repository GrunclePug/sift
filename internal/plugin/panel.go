package plugin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/grunclepug/sift/internal/app"
	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

// panel answers sift's panel in the viewer. The panel shows one page at a
// time. It draws the widgets it gets, and sends back which button was pressed
// with what the page's form says.
type panel struct {
	lib   *app.App
	cfg   config.Config
	scene *scene
	// editing are the items that the page about items is for.
	editing []int64

	// A page can set these.
	front []ref  // the items it wants in front in the viewer
	at    string // its name, if not the one it was asked by
	form  string // what its fields are about, if other pages have them too
	busy  bool   // it changes soon
}

type panelRequest struct {
	// Page is what the panel shows, such as "creator/3".
	Page string `json:"page"`
	// Do is the Do of the button that was pressed. Without it, the panel only
	// wants to see the page.
	Do   string `json:"do"`
	Form form   `json:"form"`
}

// form holds a page's fields, toggles ("1" when on) and selects by name.
type form map[string]string

type panelView struct {
	Page    string   `json:"page"`
	Widgets []widget `json:"widgets"`
	// Form names what the fields are about, so that the panel keeps what was
	// typed on the way to a page with the same. Without it, that is the page.
	Form string `json:"form,omitempty"`
	// Busy asks the panel to refresh soon, because something is running.
	Busy bool `json:"busy"`
	// Notice tells how a button's work went.
	Notice string `json:"notice,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	// Saved lets the panel forget what was typed.
	Saved bool `json:"saved,omitempty"`
}

// widget is one element of a page.
type widget struct {
	Kind string `json:"kind"`
	// Text is what the widget says. A field, toggle or select has it as label.
	Text string `json:"text,omitempty"`
	Tone string `json:"tone,omitempty"`
	// Name is where the form has the value of a field, toggle or select, of a
	// "hidden" one, or of a button that is about more than its text says. When
	// one of the last two changes, the button has to be confirmed again.
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
	// Hint is what an empty field shows.
	Hint    string   `json:"hint,omitempty"`
	Options []option `json:"options,omitempty"`
	// On marks a toggle that is on, or the button of the page being shown.
	On bool `json:"on,omitempty"`

	// A button has one of these. Open names the page to show, Do the work for
	// sift, and Action the viewer action to run on the selected items. With
	// both Action and Open, the page follows the action. A field can have a Do
	// for the Enter key.
	Open   string `json:"open,omitempty"`
	Do     string `json:"do,omitempty"`
	Action string `json:"action,omitempty"`
	// Confirm makes a button ask with this text for a second click.
	Confirm string `json:"confirm,omitempty"`

	// Items are the widgets in a row or in the card about the selection.
	Items []widget `json:"items,omitempty"`
	// Look is a place in the scene: how far right, how far below the top of
	// the scene, how deep, and how far to see around it. The button is there
	// while an axis is called Value; otherwise Hint is.
	Look *[4]float32 `json:"look,omitempty"`
}

type option struct {
	Value string `json:"value"`
	Text  string `json:"text"`
}

func text(text string) widget { return widget{Kind: "text", Text: text} }
func problem(text string) widget {
	return widget{Kind: "text", Text: text, Tone: "error"}
}
func divider() widget               { return widget{Kind: "divider"} }
func row(items ...widget) widget    { return widget{Kind: "row", Items: items} }
func open(text, page string) widget { return widget{Kind: "button", Text: text, Open: page} }
func button(text, do string) widget { return widget{Kind: "button", Text: text, Do: do} }
func onSelection(text, action string) widget {
	return widget{Kind: "button", Text: text, Action: action}
}
func stat(label string, n int, tone string) widget {
	return widget{Kind: "stat", Text: label, Value: strconv.Itoa(n), Tone: tone}
}
func field(name, label, value, hint string) widget {
	return widget{Kind: "field", Name: name, Text: label, Value: value, Hint: hint}
}
func toggle(name, label string, on bool) widget {
	return widget{Kind: "toggle", Name: name, Text: label, On: on}
}
func choice(name, label, value string, options ...option) widget {
	return widget{Kind: "select", Name: name, Text: label, Value: value, Options: options}
}

func (w widget) confirm(question string) widget {
	w.Confirm = question
	return w
}

// outcome is what pressing a button led to.
type outcome struct {
	page   string // the page to show next; empty for the same one
	notice string
	saved  bool // what the form said was used
}

// answer does what the panel asks for and describes the page to show.
func (p *panel) answer(ctx context.Context, in panelRequest) (panelView, error) {
	view := panelView{Page: in.Page}
	if in.Do != "" {
		// The host stops waiting after a while, but work that has begun must
		// not stop halfway.
		out, err := p.press(context.WithoutCancel(ctx), in)
		if err != nil {
			view.Notice, view.Failed = err.Error(), true
			if errors.Is(err, store.ErrNotFound) {
				view.Notice = "that is gone by now"
			}
		} else {
			view.Notice, view.Saved = out.notice, out.saved
			if out.page != "" {
				view.Page = out.page
			}
		}
	}
	var err error
	view.Widgets, err = p.page(ctx, view.Page)
	if errors.Is(err, store.ErrNotFound) {
		// It was deleted, or the panel is from another version.
		view.Page, p.front, p.at, p.form = tabOf(view.Page), nil, "", ""
		view.Widgets, err = p.page(ctx, view.Page)
	}
	if err != nil {
		return panelView{}, err
	}
	if p.at != "" {
		view.Page = p.at
	}
	view.Form = p.form
	p.scene.show(p.lib, p.front)
	pairs, err := p.lib.Store.DuplicatePairCounts(ctx)
	if err != nil {
		return panelView{}, err
	}
	view.Widgets = append([]widget{tabs(view.Page, pairs.Total)}, view.Widgets...)
	counts, err := p.lib.Store.Counts(ctx)
	if err != nil {
		return panelView{}, err
	}
	jobs, err := p.lib.Store.ListActiveJobs(ctx)
	view.Busy = p.busy || counts.Downloading > 0 || len(jobs) > 0
	return view, err
}

const (
	pageReview        = "review"
	pageKinds         = "kinds"          // kinds/failed has failed downloads
	pageDuplicates    = "duplicates"     // duplicates/ID of a pair
	pageAllDuplicates = "all-duplicates" // all-duplicates/ID of a pair
	pageRejected      = "rejected"       // rejected/copies has copies of others too
	pageRejectedKind  = "rejected-kind"  // rejected-kind/PART/PLATFORM/TYPE/copies
	pageLibrary       = "library"        // library/PART
	pageCategory      = "category"       // category/ID
	pageItems         = "items"          // items/PART
	pageJobs          = "jobs"           // jobs/PART
	pageJob           = "job"            // job/ID
	pageCreators      = "creators"       // creators/PART
	pageCreator       = "creator"        // creator/ID/PART
	pageEdit          = "edit"           // edit/ID of a creator
	pageDefaults      = "defaults"       // defaults/ID of a creator/PART
	pageAddSource     = "add-source"     // add-source/ID of a creator
	pageLink          = "link"           // link/ID of a creator
	pageSource        = "source"         // source/ID
	pageSourceSite    = "source-site"    // source-site/ID
)

// split takes apart a page's or button's name, such as "creator/3" or
// "creator/3/1". Numbers it does not have are 0.
func split(name string) (kind string, id int64, part int) {
	id, _ = strconv.ParseInt(word(name, 1), 10, 64)
	part, _ = strconv.Atoi(word(name, 2))
	return word(name, 0), id, part
}

// word returns one part of a name, "" if it does not have that many.
func word(name string, i int) string {
	if parts := strings.Split(name, "/"); i < len(parts) {
		return parts[i]
	}
	return ""
}

func join(kind string, id int64) string {
	return kind + "/" + strconv.FormatInt(id, 10)
}

// look is a button that shows the user the n items in front.
func look(n int) widget {
	if n == 0 {
		return text("The viewer has nothing to show here.")
	}
	return widget{
		Kind: "look", Text: "Go to them", Value: axisWall, Look: new(wallLook(n)),
		Hint: `To see them in front, open Catalog and choose the layout "sift".`,
	}
}

// heading names the page and leads back to the one above it.
func heading(above, text string) widget {
	return row(open("<", above), widget{Kind: "title", Text: short(text, maxTitleText)})
}

// tabs leads to the main pages. pairs is how many duplicates wait.
func tabs(page string, pairs int) widget {
	duplicates := "Duplicates"
	if pairs > 0 {
		duplicates += " " + strconv.Itoa(pairs)
	}
	tabs := row(open("Review", pageReview), open(duplicates, pageDuplicates), open("Rejected", pageRejected),
		open("Library", pageLibrary), open("Creators", pageCreators), open("Jobs", pageJobs))
	for i, tab := range tabs.Items {
		tabs.Items[i].On = tab.Open == tabOf(page)
	}
	return tabs
}

// tabOf returns the main page that a page belongs to.
func tabOf(page string) string {
	switch kind := word(page, 0); kind {
	case pageReview, pageDuplicates, pageRejected, pageLibrary, pageJobs:
		return kind
	case pageKinds:
		return pageReview
	case pageAllDuplicates:
		return pageDuplicates
	case pageRejectedKind:
		return pageRejected
	case pageCategory, pageItems:
		return pageLibrary
	case pageJob:
		return pageJobs
	default:
		return pageCreators
	}
}

func (p *panel) page(ctx context.Context, name string) ([]widget, error) {
	kind, id, part := split(name)
	switch kind {
	case pageReview:
		return p.reviewPage(ctx)
	case pageKinds:
		return p.kindsPage(ctx, word(name, 1))
	case pageDuplicates:
		return p.duplicatesPage(ctx, id)
	case pageAllDuplicates:
		return p.allDuplicatesPage(ctx, id)
	case pageRejected:
		return p.rejectedPage(ctx, word(name, 1))
	case pageRejectedKind:
		return p.rejectedKindPage(ctx, int(id), word(name, 2), word(name, 3), word(name, 4))
	case pageLibrary:
		return p.libraryPage(ctx, int(id))
	case pageCategory:
		return p.categoryPage(ctx, id)
	case pageItems:
		return p.itemsPage(ctx, int(id))
	case pageJobs:
		return p.jobsPage(ctx, int(id))
	case pageJob:
		return p.jobPage(ctx, id)
	case pageCreators:
		return p.creatorsPage(ctx, int(id))
	case pageCreator:
		return p.creatorPage(ctx, id, part)
	case pageEdit:
		return p.editPage(ctx, id)
	case pageDefaults:
		return p.defaultsPage(ctx, id, part)
	case pageAddSource:
		return p.addSourcePage(ctx, id)
	case pageLink:
		return p.linkPage(ctx, id)
	case pageSource:
		return p.sourcePage(ctx, id)
	case pageSourceSite:
		return p.sourceSitePage(ctx, id)
	default:
		return nil, store.ErrNotFound
	}
}

func (p *panel) press(ctx context.Context, in panelRequest) (outcome, error) {
	do, id, part := split(in.Do)
	switch do {
	case "pull-all":
		return p.pullAll(ctx)
	case "approve-kind":
		return p.approveKind(ctx, word(in.Do, 1), word(in.Do, 2), word(in.Do, 3), in.Form)
	case "pull-link":
		return p.pullLink(ctx, id, in.Form)
	case "keep_left", "keep_right", "keep_both", "reject_both":
		return p.resolvePair(ctx, id, do, in.Form)
	case "scan-duplicates":
		return p.scanDuplicates(ctx, in.Form)
	case "reject-copies":
		return p.rejectCopies(ctx, in.Form)
	case "clear-similar":
		return p.clearSimilar(ctx)
	case "add-category":
		return p.addCategory(ctx, in.Form)
	case "rename-category":
		return p.renameCategory(ctx, id, in.Form)
	case "delete-category":
		return p.deleteCategory(ctx, id)
	case "categorize":
		return p.categorize(ctx, id, part == 1)
	case "delete-items":
		return p.deleteItems(ctx, in.Form)
	case "add-creator":
		return p.addCreator(ctx, in.Form)
	case "edit-creator":
		return p.editCreator(ctx, id, in.Form)
	case "default-category":
		return p.setDefault(ctx, id, int64(part), word(in.Do, 3) == "1")
	case "pull-creator":
		return p.pullCreator(ctx, id)
	case "delete-creator":
		return p.deleteCreator(ctx, id)
	case "add-source":
		return p.addSource(ctx, id, in.Form)
	case "save-source":
		return p.saveSource(ctx, id, in.Form)
	case "save-source-site":
		return p.saveSourceSite(ctx, id, in.Form)
	case "pull-source":
		return p.pullSource(ctx, id, p.lib.Manager.EnqueuePullSource)
	case "rescan-source":
		return p.pullSource(ctx, id, p.lib.Manager.EnqueuePullSourceFull)
	case "remove-source":
		return p.removeSource(ctx, id)
	default:
		return outcome{}, fmt.Errorf("this sift cannot %q; restart the viewer", do)
	}
}

// part returns the part of a long list to show, and its number brought in
// range.
func part[T any](all []T, at, size int) ([]T, int) {
	at = max(min(at, (len(all)-1)/size), 0)
	return all[at*size : min((at+1)*size, len(all))], at
}

// pager leads to the other parts of a long list, whose pages have the given
// names. It returns nothing when the page shows all of it.
func pager(name func(part int) string, at, size, total int) []widget {
	last := (total - 1) / size
	if last <= 0 {
		return nil
	}
	line := row()
	if at > 0 {
		line.Items = append(line.Items, open("<", name(at-1)))
	}
	line.Items = append(line.Items, text(fmt.Sprintf("%d of %d", at+1, last+1)))
	if at < last {
		line.Items = append(line.Items, open(">", name(at+1)))
	}
	return []widget{line}
}

// plural puts a count before a noun that takes an s.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
