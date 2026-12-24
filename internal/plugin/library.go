package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"

	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

const (
	// How many categories a page has room for, as a list and as buttons.
	shownCategories = 6
	shownChips      = 9

	maxChipText = 20
)

func (p *panel) libraryPage(ctx context.Context, at int) ([]widget, error) {
	categories, err := p.lib.Store.ListCategories(ctx)
	if err != nil {
		return nil, err
	}
	page := []widget{{
		Kind: "selection", Text: "Select items to sort them into categories or delete them.",
		Items: []widget{editSelected()},
	}}
	if len(categories) == 0 {
		page = append(page, text("No categories yet."))
	}
	shown, at := part(categories, at, shownCategories)
	for _, category := range shown {
		page = append(page, row(
			open(short(category.Name, maxNameText), join(pageCategory, category.ID)),
			text(fmt.Sprintf("%d in the library", category.ApprovedCount)),
		))
	}
	page = append(page, pager(func(at int) string { return join(pageLibrary, int64(at)) }, at, shownCategories, len(categories))...)
	name := field("name", "New category", "", "Name")
	name.Do = "add-category"
	return append(page, divider(), name, button("Add category", "add-category")), nil
}

func (p *panel) addCategory(ctx context.Context, form form) (outcome, error) {
	category, err := p.lib.Store.CreateCategory(ctx, form["name"], "")
	if err != nil {
		return outcome{}, err
	}
	return outcome{notice: "Added " + category.Name, saved: true}, nil
}

func (p *panel) category(ctx context.Context, id int64) (store.Category, error) {
	categories, err := p.lib.Store.ListCategories(ctx)
	if err != nil {
		return store.Category{}, err
	}
	for _, category := range categories {
		if category.ID == id {
			return category, nil
		}
	}
	return store.Category{}, store.ErrNotFound
}

func (p *panel) categoryPage(ctx context.Context, id int64) ([]widget, error) {
	category, err := p.category(ctx, id)
	if err != nil {
		return nil, err
	}
	name := field("name", "Name", category.Name, "Name")
	name.Do = join("rename-category", id)
	return []widget{
		heading(pageLibrary, category.Name),
		name,
		button("Save", name.Do),
		divider(),
		text("Deleting a category keeps its items."),
		button("Delete category", join("delete-category", id)).confirm("Delete? Its items stay"),
	}, nil
}

func (p *panel) renameCategory(ctx context.Context, id int64, form form) (outcome, error) {
	category, err := p.category(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if err := p.lib.Store.UpdateCategory(ctx, id, form["name"], category.Color); err != nil {
		return outcome{}, err
	}
	return outcome{page: pageLibrary, notice: "Saved", saved: true}, nil
}

func (p *panel) deleteCategory(ctx context.Context, id int64) (outcome, error) {
	category, err := p.category(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if err := p.lib.Store.DeleteCategory(ctx, id); err != nil {
		return outcome{}, err
	}
	return outcome{page: pageLibrary, notice: "Deleted " + category.Name, saved: true}, nil
}

// chips has a button for each category, which turns it on or off for total
// things. with counts those that have it now.
func chips(categories []store.Category, at, total int, with map[int64]int, page func(part int) string, do func(category int64, on int) string) []widget {
	if len(categories) == 0 {
		return []widget{text("No categories yet."), open("Add a category", pageLibrary)}
	}
	shown, at := part(categories, at, shownChips)
	buttons := row()
	for _, category := range shown {
		label := short(category.Name, maxChipText)
		n := with[category.ID]
		if n > 0 && n < total {
			label += fmt.Sprintf(" (%d)", n)
		}
		chip := button(label, do(category.ID, 1))
		if n == total {
			chip = button(label, do(category.ID, 0))
			chip.On = true
		}
		buttons.Items = append(buttons.Items, chip)
	}
	return append([]widget{buttons}, pager(page, at, shownChips, len(categories))...)
}

// editSelected is the button that opens the page about the selected items.
func editSelected() widget {
	edit := onSelection("Edit", "edit_selected")
	edit.Open = pageItems
	return edit
}

// edit makes the panel's page about items show these. Only an action learns
// which items are selected.
func (p *Plugin) edit(_ context.Context, _ *sp.Context, in *sp.ActionExecuteParams) (*sp.ActionExecuteResult, error) {
	var items []int64
	for _, key := range in.ItemKeys {
		if id, ok := itemID(key); ok {
			items = append(items, id)
		}
	}
	if len(items) == 0 {
		return nil, errors.New("select items of the library or the review queue")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.editing = items
	return &sp.ActionExecuteResult{Effects: []sp.TypedEffect{}}, nil
}

// items returns the items the user is editing, without those that are gone.
func (p *panel) items(ctx context.Context) ([]store.Item, error) {
	var items []store.Item
	for _, id := range p.editing {
		item, err := p.lib.Store.GetItem(ctx, id)
		if errors.Is(err, store.ErrNotFound) || item.Status == store.StatusRejected {
			continue
		}
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil, store.ErrNotFound
	}
	return items, nil
}

func (p *panel) itemsPage(ctx context.Context, at int) ([]widget, error) {
	items, err := p.items(ctx)
	if err != nil {
		return nil, err
	}
	categories, err := p.lib.Store.ListCategories(ctx)
	if err != nil {
		return nil, err
	}
	p.form = pageItems + " " + names(p.editing)
	with := make(map[int64]int)
	var states []string
	count := make(map[string]int)
	for _, item := range items {
		for _, category := range item.Categories {
			with[category.ID]++
		}
		state := where(item)
		if count[state]++; count[state] == 1 {
			states = append(states, state)
		}
	}

	var page []widget
	if len(items) == 1 {
		item := items[0]
		title := item.Title
		if title == "" {
			title = "Without a title"
		}
		page = append(page, heading(pageLibrary, title), text(item.CreatorName+", "+where(item)), text(facts(item, "")))
		if item.Status == store.StatusFailed && item.ErrorMessage != "" {
			page = append(page, problem(short(item.ErrorMessage, maxJobText)))
		}
	} else {
		for i, state := range states {
			states[i] = fmt.Sprintf("%d %s", count[state], state)
		}
		page = append(page, heading(pageLibrary, plural(len(items), "item")), text(strings.Join(states, ", ")))
	}
	page = append(page, divider(), widget{Kind: "title", Text: "Categories"})
	page = append(page, chips(categories, at, len(items), with,
		func(at int) string { return join(pageItems, int64(at)) },
		func(category int64, on int) string { return fmt.Sprintf("categorize/%d/%d", category, on) },
	)...)
	page = append(page, divider())
	if saved := count[whereSaved]; saved > 0 {
		page = append(page,
			widget{Kind: "hidden", Name: "seen", Value: savedNames(items)},
			toggle("remember", "Move to Rejected, so pulls skip it", true),
			button("Delete from the library", "delete-items").confirm("Delete "+plural(saved, "file")+"?"),
		)
	} else {
		page = append(page, text("Approve or reject on the Review page."))
	}
	return page, nil
}

func (p *panel) categorize(ctx context.Context, category int64, on bool) (outcome, error) {
	items, err := p.items(ctx)
	if err != nil {
		return outcome{}, err
	}
	ids := make([]int64, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return outcome{}, p.lib.Store.CategorizeItems(ctx, ids, category, on)
}

// savedNames names the approved ones of items, so that only what the user saw
// is deleted.
func savedNames(items []store.Item) string {
	var ids []int64
	for _, item := range items {
		if item.Status == store.StatusApproved {
			ids = append(ids, item.ID)
		}
	}
	return names(ids)
}

// deleteItems deletes the approved ones. Others are for the review.
func (p *panel) deleteItems(ctx context.Context, form form) (outcome, error) {
	items, err := p.items(ctx)
	if err != nil {
		return outcome{}, err
	}
	if savedNames(items) != form["seen"] {
		return outcome{}, errors.New("these are other items now; have another look")
	}
	deleted := 0
	for _, item := range items {
		if item.Status != store.StatusApproved {
			continue
		}
		err := p.lib.Manager.DeleteItem(ctx, item.ID, form["remember"] != "")
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return outcome{}, fmt.Errorf("deleted %s, then: %w", plural(deleted, "item"), err)
		}
		deleted++
	}
	return outcome{page: pageLibrary, notice: "Deleted " + plural(deleted, "item")}, nil
}

const whereSaved = "in the library"

// where is an item's status within a sentence.
func where(item store.Item) string {
	if item.Status == store.StatusApproved {
		return whereSaved
	}
	return strings.ToLower(statusLabel(item.Status))
}

// facts says what an item is. note is about its size.
func facts(item store.Item, note string) string {
	return about(siteAndType(item.Platform, item.MediaType), views.FormatResolution(item.Width, item.Height)+note,
		views.FormatDuration(item.DurationSeconds), views.FormatBytes(item.FileSize))
}
