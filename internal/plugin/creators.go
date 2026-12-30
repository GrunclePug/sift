package plugin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/ingest"
	"github.com/grunclepug/sift/internal/store"
	"github.com/grunclepug/sift/internal/views"
)

const (
	// How many creators, and sources of one creator, a page has room for.
	shownCreators = 8
	shownSources  = 6

	maxErrorText = 300
	maxNameText  = 32
	maxTitleText = 60
)

func (p *panel) creatorsPage(ctx context.Context, at int) ([]widget, error) {
	creators, err := p.lib.Store.ListCreators(ctx)
	if err != nil {
		return nil, err
	}
	var page []widget
	if len(creators) == 0 {
		page = append(page, text("Add someone whose videos and posts sift should collect."))
	}
	shown, at := part(creators, at, shownCreators)
	for _, creator := range shown {
		about := fmt.Sprintf("%d to review", creator.PendingCount)
		if trouble := worstTrouble(creator.Sources); trouble != "" {
			about += ", " + trouble
		}
		page = append(page, row(open(short(creator.Name, maxNameText), join(pageCreator, creator.ID)), text(about)))
	}
	page = append(page, pager(func(at int) string { return join(pageCreators, int64(at)) }, at, shownCreators, len(creators))...)
	name := field("name", "New creator", "", "Name")
	name.Do = "add-creator"
	return append(page, divider(), name, button("Add creator", "add-creator")), nil
}

func (p *panel) creatorPage(ctx context.Context, id int64, at int) ([]widget, error) {
	creator, err := p.lib.Store.GetCreator(ctx, id)
	if err != nil {
		return nil, err
	}
	page := []widget{heading(pageCreators, creator.Name)}
	if creator.Notes != "" {
		page = append(page, text(short(creator.Notes, maxErrorText)))
	}
	do := row()
	if len(creator.Sources) > 0 {
		do.Items = append(do.Items, button("Pull", join("pull-creator", id)))
	}
	do.Items = append(do.Items, open("Add source", join(pageAddSource, id)), open("Save link", join(pageLink, id)), open("Edit", join(pageEdit, id)))
	page = append(page, text(fmt.Sprintf("%d to review, %d in the library", creator.PendingCount, creator.ApprovedCount)), do, divider())
	if len(creator.Sources) == 0 {
		page = append(page, text("No sources yet. Add the pages sift should watch."))
	}
	shown, at := part(creator.Sources, at, shownSources)
	for _, src := range shown {
		line := row(open(sourceName(src), join(pageSource, src.ID)))
		switch trouble := pullTrouble(src); {
		case !src.Enabled:
			line.Items = append(line.Items, text("off"))
		case trouble == pullInterrupted:
			line.Items = append(line.Items, text(trouble))
		case trouble != "":
			line.Items = append(line.Items, problem(trouble))
		}
		page = append(page, line)
	}
	return append(page, pager(func(at int) string { return join(join(pageCreator, id), int64(at)) }, at, shownSources, len(creator.Sources))...), nil
}

func (p *panel) linkPage(ctx context.Context, creatorID int64) ([]widget, error) {
	creator, err := p.lib.Store.GetCreator(ctx, creatorID)
	if err != nil {
		return nil, err
	}
	return append([]widget{heading(join(pageCreator, creatorID), creator.Name)}, linkForm(creatorID)...), nil
}

func (p *panel) editPage(ctx context.Context, id int64) ([]widget, error) {
	creator, err := p.lib.Store.GetCreator(ctx, id)
	if err != nil {
		return nil, err
	}
	items := creator.PendingCount + creator.ApprovedCount
	return []widget{
		heading(join(pageCreator, id), creator.Name),
		field("name", "Name", creator.Name, "Name"),
		field("notes", "Notes", creator.Notes, "Anything to remember"),
		row(button("Save", join("edit-creator", id)), open("Categories", join(pageDefaults, id))),
		divider(),
		text("Deleting a creator deletes their items and files too. What you rejected stays rejected."),
		button("Delete creator", join("delete-creator", id)).confirm("Delete with " + plural(items, "item") + "?"),
	}, nil
}

// defaultsPage chooses the categories that new items of a creator start with.
func (p *panel) defaultsPage(ctx context.Context, id int64, at int) ([]widget, error) {
	creator, err := p.lib.Store.GetCreator(ctx, id)
	if err != nil {
		return nil, err
	}
	categories, err := p.lib.Store.ListCategories(ctx)
	if err != nil {
		return nil, err
	}
	with := make(map[int64]int)
	for _, category := range creator.Categories {
		with[category.ID] = 1
	}
	return append([]widget{
		heading(join(pageEdit, id), "Categories of "+creator.Name),
		text("New items from this creator start with the categories that are on."),
	}, chips(categories, at, 1, with,
		func(at int) string { return join(join(pageDefaults, id), int64(at)) },
		func(category int64, on int) string { return fmt.Sprintf("default-category/%d/%d/%d", id, category, on) },
	)...), nil
}

func (p *panel) setDefault(ctx context.Context, id, category int64, on bool) (outcome, error) {
	creator, err := p.lib.Store.GetCreator(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	var categories []int64
	for _, c := range creator.Categories {
		if c.ID != category {
			categories = append(categories, c.ID)
		}
	}
	if on {
		categories = append(categories, category)
	}
	return outcome{}, p.lib.Store.UpdateCreator(ctx, id, creator.Name, creator.Notes, categories)
}

func (p *panel) addCreator(ctx context.Context, form form) (outcome, error) {
	creator, err := p.lib.Store.CreateCreator(ctx, form["name"], "", nil)
	if err != nil {
		return outcome{}, err
	}
	return outcome{page: join(pageAddSource, creator.ID), notice: "Added " + creator.Name, saved: true}, nil
}

func (p *panel) editCreator(ctx context.Context, id int64, form form) (outcome, error) {
	categories, err := p.lib.Store.ListCreatorCategories(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	keep := make([]int64, len(categories))
	for i, category := range categories {
		keep[i] = category.ID
	}
	if err := p.lib.Store.UpdateCreator(ctx, id, form["name"], form["notes"], keep); err != nil {
		return outcome{}, err
	}
	return outcome{page: join(pageCreator, id), notice: "Saved", saved: true}, nil
}

func (p *panel) pullCreator(ctx context.Context, id int64) (outcome, error) {
	n, err := p.lib.Manager.EnqueuePullCreator(ctx, id)
	return pullStarted(n), err
}

func (p *panel) deleteCreator(ctx context.Context, id int64) (outcome, error) {
	creator, err := p.lib.Store.GetCreator(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if err := p.lib.Manager.DeleteCreator(ctx, id); err != nil {
		return outcome{}, err
	}
	return outcome{page: pageCreators, notice: "Deleted " + creator.Name + " and their files", saved: true}, nil
}

func (p *panel) addSourcePage(ctx context.Context, creatorID int64) ([]widget, error) {
	creator, err := p.lib.Store.GetCreator(ctx, creatorID)
	if err != nil {
		return nil, err
	}
	address := field("address", "Address or handle", "", "https://... or @handle")
	address.Do = join("add-source", creatorID)
	return []widget{
		heading(join(pageCreator, creatorID), creator.Name),
		text("What should sift watch? Paste the address of a channel or profile, or enter a handle and choose its site."),
		address,
		choice("site", "Site", "", append([]option{{"", "From the address"}}, sites()...)...),
		button("Add source", join("add-source", creatorID)),
	}, nil
}

func sites() []option {
	var out []option
	for _, platform := range []string{store.PlatformYouTube, store.PlatformTwitter, store.PlatformInstagram, store.PlatformGeneric} {
		out = append(out, option{platform, siteName(platform)})
	}
	return out
}

func siteName(platform string) string {
	if platform == store.PlatformGeneric {
		return "Another site"
	}
	return views.PlatformLabel(platform)
}

func (p *panel) addSource(ctx context.Context, creatorID int64, form form) (outcome, error) {
	src := store.Source{CreatorID: creatorID, Platform: form["site"], IncludeVideos: true, IncludeShorts: true, IncludeImages: true, Enabled: true}
	if err := ingest.SetSourceInput(&src, form["address"]); err != nil {
		return outcome{}, err
	}
	// The web page suggests the same.
	src.IncludeShorts = src.Platform != store.PlatformTwitter
	src.IncludeImages = src.Platform != store.PlatformYouTube
	src, err := p.lib.Store.CreateSource(ctx, src)
	if err != nil {
		return outcome{}, err
	}
	return outcome{page: join(pageSource, src.ID), notice: "Added " + sourceName(src), saved: true}, nil
}

func (p *panel) sourcePage(ctx context.Context, id int64) ([]widget, error) {
	src, err := p.lib.Store.GetSource(ctx, id)
	if err != nil {
		return nil, err
	}
	jobs, err := p.lib.Store.ListActiveJobs(ctx)
	if err != nil {
		return nil, err
	}
	page := []widget{heading(join(pageCreator, src.CreatorID), sourceName(src))}
	pulls := row(button("Pull", join("pull-source", id)))
	at, err := time.Parse(time.RFC3339, src.LastPulledAt)
	switch {
	case pulling(jobs, id):
		page = append(page, text("Being pulled now"))
	case err != nil:
		page = append(page, text("Not pulled yet"))
	default:
		page = append(page, text("Last pull: "+at.Local().Format("2006-01-02 15:04")))
	}
	if err == nil {
		pulls.Items = append(pulls.Items, button("Full rescan", join("rescan-source", id)))
	}
	switch src.LastError {
	case "":
	case store.PullInterrupted:
		page = append(page, text(src.LastError))
	default:
		page = append(page, problem(short(src.LastError, maxErrorText)))
	}
	return append(page, pulls, divider(),
		toggle("on", "Pull with the others", src.Enabled),
		toggle("videos", "Videos", src.IncludeVideos),
		toggle("shorts", "Shorts and reels", src.IncludeShorts),
		toggle("images", "Images", src.IncludeImages),
		toggle("stage", "Download videos before review", src.StageVideos),
		button("Save", join("save-source", id)),
		divider(),
		row(open("Address and downloads", join(pageSourceSite, id)), button("Remove", join("remove-source", id)).confirm("Remove? Its items stay")),
	), nil
}

func (p *panel) saveSource(ctx context.Context, id int64, form form) (outcome, error) {
	src, err := p.lib.Store.GetSource(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	src.Enabled = form["on"] != ""
	src.IncludeVideos = form["videos"] != ""
	src.IncludeShorts = form["shorts"] != ""
	src.IncludeImages = form["images"] != ""
	src.StageVideos = form["stage"] != ""
	return p.updateSource(ctx, src, src.Label)
}

func (p *panel) sourceSitePage(ctx context.Context, id int64) ([]widget, error) {
	src, err := p.lib.Store.GetSource(ctx, id)
	if err != nil {
		return nil, err
	}
	return []widget{
		heading(join(pageSource, id), sourceName(src)),
		field("address", "Address or handle", src.Label, "https://... or @handle"),
		choice("site", "Site", src.Platform, sites()...),
		choice("height", "Best video quality", strconv.Itoa(max(src.MaxVideoHeight, -1)),
			option{"0", "Default"}, option{"720", "720p"}, option{"1080", "1080p"}, option{"1440", "1440p"}, option{"2160", "2160p (4K)"}, option{"-1", "No limit"}),
		choice("extractor", "Downloader", src.Extractor,
			option{store.ExtractorAuto, "Auto"}, option{store.ExtractorYTDLP, "yt-dlp"}, option{store.ExtractorGalleryDL, "gallery-dl"}),
		field("browser", "Cookies from browser", src.CookiesFromBrowser, "Default: "+ingest.DescribeGlobalCookies(p.cfg)),
		field("cookies", "Cookies file", src.CookiesFile, "None"),
		button("Save", join("save-source-site", id)),
	}, nil
}

func (p *panel) saveSourceSite(ctx context.Context, id int64, form form) (outcome, error) {
	src, err := p.lib.Store.GetSource(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if src.MaxVideoHeight, err = strconv.Atoi(form["height"]); err != nil {
		return outcome{}, errors.New("choose a video quality")
	}
	src.Platform, src.Extractor = form["site"], form["extractor"]
	src.CookiesFromBrowser, src.CookiesFile = strings.TrimSpace(form["browser"]), strings.TrimSpace(form["cookies"])
	return p.updateSource(ctx, src, form["address"])
}

func (p *panel) updateSource(ctx context.Context, src store.Source, address string) (outcome, error) {
	if err := ingest.SetSourceInput(&src, address); err != nil {
		return outcome{}, err
	}
	if err := p.lib.Store.UpdateSource(ctx, src); err != nil {
		return outcome{}, err
	}
	return outcome{page: join(pageSource, src.ID), notice: "Saved", saved: true}, nil
}

func (p *panel) pullSource(ctx context.Context, id int64, enqueue func(context.Context, int64) (int64, error)) (outcome, error) {
	job, err := enqueue(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if job == 0 {
		return outcome{notice: "This source is already being pulled"}, nil
	}
	return pullStarted(1), nil
}

func (p *panel) removeSource(ctx context.Context, id int64) (outcome, error) {
	src, err := p.lib.Store.GetSource(ctx, id)
	if err != nil {
		return outcome{}, err
	}
	if err := p.lib.Store.DeleteSource(ctx, id); err != nil {
		return outcome{}, err
	}
	return outcome{page: join(pageCreator, src.CreatorID), notice: "Removed " + sourceName(src), saved: true}, nil
}

// What can have gone wrong with the last pull of a source, from bad to worse.
const (
	pullInterrupted = "pull interrupted"
	pullNoLogin     = "not logged in"
	pullErrors      = "pull errors"
)

// pullTrouble says what went wrong the last time with a source sift pulls.
func pullTrouble(src store.Source) string {
	switch {
	case !src.Enabled || src.LastError == "":
		return ""
	case src.LastError == store.PullInterrupted:
		return pullInterrupted
	case strings.HasPrefix(src.LastError, ingest.NotLoggedIn):
		return pullNoLogin
	default:
		return pullErrors
	}
}

func worstTrouble(sources []store.Source) string {
	for _, trouble := range []string{pullErrors, pullNoLogin, pullInterrupted} {
		if slices.ContainsFunc(sources, func(src store.Source) bool { return pullTrouble(src) == trouble }) {
			return trouble
		}
	}
	return ""
}

func pulling(jobs []store.Job, sourceID int64) bool {
	return slices.ContainsFunc(jobs, func(job store.Job) bool {
		return job.Kind == store.JobKindPull && job.SourceID == sourceID
	})
}

// sourceName is a source's site and handle, or its address if that says more.
func sourceName(src store.Source) string {
	u, err := url.Parse(src.InputURL)
	if err != nil {
		return short(src.InputURL, maxNameText)
	}
	handle := strings.Trim(u.Path, "/")
	if src.Platform == store.PlatformGeneric || ingest.DetectPlatform(src.InputURL) != src.Platform || handle == "" || strings.Contains(handle, "/") || u.RawQuery != "" {
		_, address, _ := strings.Cut(src.InputURL, "://")
		return short(strings.TrimPrefix(address, "www."), maxNameText)
	}
	return short(views.PlatformLabel(src.Platform)+" @"+strings.TrimPrefix(handle, "@"), maxNameText)
}

// short puts text on one line and cuts it to at most the width of n characters.
// Those of Chinese, Japanese and Korean, and emoji, are about twice as wide as
// others.
func short(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	end, width := 0, 0
	for at, char := range text {
		if width < n {
			end = at
		}
		width++
		if char >= 0x1100 {
			width++
		}
		if width > n {
			return text[:end] + "…"
		}
	}
	return text
}
