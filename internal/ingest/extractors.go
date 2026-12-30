package ingest

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

// ToolCheck reports availability of an external runtime dependency.
type ToolCheck struct {
	Name      string
	Binary    string
	Available bool
	Path      string
	Purpose   string
}

// CheckTools probes PATH for yt-dlp, gallery-dl, ffmpeg, and ffprobe.
func CheckTools(cfg config.Config) []ToolCheck {
	specs := []struct {
		name, bin, purpose string
	}{
		{"yt-dlp", cfg.YTDLPBin, "YouTube videos/Shorts and video downloads"},
		{"gallery-dl", cfg.GalleryDLBin, "Twitter/X and Instagram photos/videos"},
		{"ffmpeg", cfg.FFmpegBin, "Video merging, animations and thumbnails"},
		{"ffprobe", cfg.FFprobeBin, "Video dimensions and duration probing"},
	}
	out := make([]ToolCheck, 0, len(specs))
	for _, sp := range specs {
		p, err := exec.LookPath(sp.bin)
		out = append(out, ToolCheck{
			Name:      sp.name,
			Binary:    sp.bin,
			Available: err == nil,
			Path:      p,
			Purpose:   sp.purpose,
		})
	}
	return out
}

// ErrStopDiscovery may be returned by a Stream* callback to stop extractor
// pagination early without treating the termination as an error.
var ErrStopDiscovery = errors.New("stop discovery")

// DiscoveredEntry is a normalized item returned by yt-dlp or gallery-dl discovery.
type DiscoveredEntry struct {
	Platform        string
	Site            string // what SourceItemID starts with, if it needs one
	Extractor       string // the one of yt-dlp that knows the site, such as TwitchVod
	SourceItemID    string
	File            string   // what SourceItemID ends with, if other files of the post would have the same
	OldFile         string   // see findPost
	VideoID         string   // the ID that yt-dlp has for one of the videos of a page
	Number          int      // where it is among the videos of a page, counting from 1, or 0 if it isn't one of several
	Name            string   // what yt-dlp calls the video
	Files           []string // the addresses of the file of a video that has no ID, the one to save first
	More            bool     // whether another video follows that was listed with this one, so that a pull can't stop here
	PostKey         string
	SourceURL       string
	CanonicalURL    string
	Title           string
	Description     string
	MediaType       string // video, short, image
	PublishedAt     string
	ThumbURL        string
	RemoteMediaURL  string
	VideoURL        string // the video itself, if yt-dlp's listing has it
	Ext             string
	Width           int
	Height          int
	DurationSeconds float64
	Pinned          bool
}

// item returns what is needed to download the entry.
func (e DiscoveredEntry) item() store.Item {
	return store.Item{
		Platform: e.Platform, SourceItemID: e.SourceItemID, SourceURL: e.SourceURL, CanonicalURL: e.CanonicalURL,
		MediaType: e.MediaType, RemoteMediaURL: e.RemoteMediaURL, DurationSeconds: e.DurationSeconds,
	}
}

// withSite makes the ID that the entry has on its site differ from those of other
// sites, which number their posts themselves. Sites with a platform of their own
// don't need that.
func (e DiscoveredEntry) withSite(site string) DiscoveredEntry {
	if e.Platform != store.PlatformGeneric || site == "" {
		return e
	}
	e.Site = site
	e.SourceItemID = site + " " + e.SourceItemID
	e.PostKey = site + " " + e.PostKey
	return e
}

// withFile makes the ID differ from those of the post's other files, by the
// address of the file. If the post has an address, the entry's ends the same way
// instead of with a number.
func (e DiscoveredEntry) withFile(address string) DiscoveredEntry {
	e.File = fileKey(address)
	e.SourceItemID += "#" + e.File
	if fileKey(e.SourceURL) != e.File {
		e.CanonicalURL = CanonicalizeURL(e.Platform, e.SourceURL) + "#" + e.File
	}
	return e
}

// fileKey names a file by its address. The server and the parameters don't
// count, as sites change them from one listing to the next.
func fileKey(address string) string {
	if u, err := url.Parse(strings.TrimPrefix(address, "ytdl:")); err == nil {
		address = u.Path
	}
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:6])
}

// oldIDs returns the other IDs that the entry can be saved with. 0.11.2 had none
// with a site, and 0.11.4 named some sites in another way. All files that a site
// doesn't number had the ID of their post until 0.11.6, and a post's only file
// still has. The post may have had more of them before.
func (e DiscoveredEntry) oldIDs() []string {
	if e.Site == "" {
		return nil
	}
	shared := e.SourceItemID
	if e.File != "" {
		shared = strings.TrimSuffix(shared, "#"+e.File)
	}
	ids := []string{strings.TrimPrefix(shared, e.Site+" ")}
	if site, _, ok := strings.Cut(e.Site, "/"); ok {
		ids = append(ids, site+" "+ids[0])
	}
	if e.Extractor == "Txxx" { // see siteName
		ids = append(ids, siteHost(e.SourceURL)+" "+ids[0])
	}
	if e.File != "" {
		ids = append(ids, shared)
	} else if e.Extractor == "" {
		ids = append(ids, e.withFile(e.RemoteMediaURL).SourceItemID)
	}
	return ids
}

// is reports whether an item found at the same address is this entry.
func (e DiscoveredEntry) is(item store.Item) bool {
	if file := videoFile(item); file != "" && len(e.Files) > 0 {
		return e.hasVideo(file) // others can have had the same ID
	}
	return item.SourceItemID == e.SourceItemID || slices.Contains(e.oldIDs(), item.SourceItemID) && e.hasFile(item.RemoteMediaURL) || e.isVideo(item)
}

// hasFile reports whether an item with an old ID can be this entry, and not
// another file of its post.
func (e DiscoveredEntry) hasFile(file string) bool {
	return e.File == "" || e.File == fileKey(file)
}

// mayBe reports whether an item that was saved with the address of the entry can
// be the same video. The address of one of the videos of a page only says where on
// the page it is, and that changes when others are added. So what yt-dlp called
// the item decides, unless gallery-dl named it.
func (e DiscoveredEntry) mayBe(saved store.Item) bool {
	ids, ok := videoIDs(saved)
	return e.VideoID == "" || !ok || slices.Contains(ids, e.VideoID)
}

// isVideo reports whether an item that was found on the page of the entry is the
// same video, for one that has no ID. Its file decides. Items of 0.11.7 and older
// may only know their position, or what yt-dlp called the video there.
func (e DiscoveredEntry) isVideo(item store.Item) bool {
	if file := videoFile(item); file != "" || len(e.Files) == 0 {
		return e.hasVideo(file)
	}
	ids, ok := videoIDs(item)
	return item.CanonicalURL == numbered(CanonicalizeURL(e.Platform, e.SourceURL), e.Number) &&
		(!ok || len(ids) == 0 || slices.Contains(ids, e.Name))
}

// hasVideo reports whether a video without an ID has this file. A site can add
// other sizes of it later, so that another one is the best.
func (e DiscoveredEntry) hasVideo(file string) bool {
	return slices.ContainsFunc(e.Files, func(address string) bool { return fileKey(address) == file })
}

// byFile makes the entry known by its file instead of its position on the page.
func (e DiscoveredEntry) byFile() DiscoveredEntry {
	e.RemoteMediaURL = pageLink(e.SourceURL, "file", fileKey(e.Files[0]))
	if e.Number == 0 {
		return e // the only one there, which the address of the page stands for
	}
	e.SourceItemID = addressHash(CanonicalizeURL(e.Platform, e.SourceURL))
	return e.withFile(e.Files[0])
}

// videoFile returns the fileKey of an item's video that was found on a page and
// has no ID. It returns "" if that isn't known.
func videoFile(item store.Item) string {
	if _, file := readPageLink(item, "file"); file != "" {
		return file
	}
	// gallery-dl gave the address of the file until 0.11.7.
	ids, ok := videoIDs(item)
	link, isLinked := strings.CutPrefix(item.RemoteMediaURL, "ytdl:")
	if !ok || !isLinked || len(ids) > 0 || CanonicalizeURL(item.Platform, link) == CanonicalizeURL(item.Platform, item.SourceURL) {
		return ""
	}
	return fileKey(link)
}

// numbered returns the address of one of the videos of a page, or of the page
// itself for the first one.
func numbered(page string, number int) string {
	if number > 1 {
		return fmt.Sprintf("%s#%d", page, number)
	}
	return page
}

// pageLink is the link of a video that was found on a page. It says how to know
// the video, by its "id" or its "file", as its position can become that of
// another one.
func pageLink(page, by, value string) string {
	return "ytdl:" + page + "#" + by + "=" + url.QueryEscape(value)
}

// readPageLink reads the pageLink of an item. It returns "" if there is none.
func readPageLink(item store.Item, by string) (page, value string) {
	link, ok := strings.CutPrefix(item.RemoteMediaURL, "ytdl:")
	i := strings.LastIndex(link, "#"+by+"=")
	if !ok || i < 0 || CanonicalizeURL(item.Platform, link[:i]) != CanonicalizeURL(item.Platform, item.SourceURL) {
		return "", ""
	}
	value, err := url.QueryUnescape(link[i+len("#"+by+"="):])
	if err != nil {
		return "", ""
	}
	return link[:i], value
}

// videoIDs returns what yt-dlp may call the video of an item, which differs from
// the item's ID by the site in front since 0.11.4. It returns nothing if the site
// gave the video no ID. ok is false if the ID is one of gallery-dl's.
func videoIDs(item store.Item) (ids []string, ok bool) {
	if _, id := readPageLink(item, "id"); id != "" {
		return []string{id}, true
	}
	if _, file := readPageLink(item, "file"); file != "" {
		return nil, true
	}
	id, link := item.SourceItemID, item.RemoteMediaURL
	byYTDLP := link == "" || link == item.SourceURL || strings.HasPrefix(link, "ytdl:")
	if strings.Contains(id, "://") || strings.HasPrefix(id, addressHash(item.CanonicalURL)) {
		return nil, byYTDLP
	}
	if !byYTDLP || link != item.SourceURL && strings.HasSuffix(id, "_"+strconv.Itoa(fileNumber(item))) {
		return nil, false
	}
	if _, short, ok := strings.Cut(id, " "); ok {
		return []string{id, short}, true
	}
	return []string{id}, true
}

// addressHash is what the ID of a video starts with if its site gives it none.
func addressHash(canonicalURL string) string {
	sum := sha256.Sum256([]byte(canonicalURL))
	return hex.EncodeToString(sum[:6])
}

// isFile reports whether SourceURL is the address of the file, as gallery-dl gave
// none of the post.
func (e DiscoveredEntry) isFile() bool {
	return isFileURL(e.SourceURL) || e.MediaType == store.MediaImage && e.SourceURL == e.RemoteMediaURL
}

// DiscoverYTDLP enumerates all entries via yt-dlp --flat-playlist --dump-json.
func DiscoverYTDLP(ctx context.Context, cfg config.Config, src store.Source, target PullTarget) ([]DiscoveredEntry, error) {
	var out []DiscoveredEntry
	err := StreamYTDLP(ctx, cfg, src, target, func(e DiscoveredEntry) error {
		out = append(out, e)
		return nil
	})
	return out, err
}

// StreamYTDLP streams entries line-by-line via yt-dlp --flat-playlist --dump-json,
// invoking onEntry as each item arrives. Returning ErrStopDiscovery stops early cleanly.
// A listing that broke off returns an error after its entries.
func StreamYTDLP(ctx context.Context, cfg config.Config, src store.Source, target PullTarget, onEntry func(DiscoveredEntry) error) error {
	page := pageVideos{onEntry: onEntry, visit: visitWith(ctx, cfg, src)}
	err := flushed(streamYTDLP(ctx, cfg, src, target, page.add), page.flush)
	return errors.Join(err, page.failed)
}

// listPage lists the videos of a page. The files of those without an ID can be
// different ones with every visit.
func listPage(ctx context.Context, cfg config.Config, src store.Source, address string) ([]DiscoveredEntry, error) {
	src.Platform = store.PlatformGeneric // the only one where videos have a VideoID or Files
	var entries []DiscoveredEntry
	page := pageVideos{onEntry: func(entry DiscoveredEntry) error {
		entries = append(entries, entry)
		return nil
	}}
	err := flushed(streamYTDLP(ctx, cfg, src, PullTarget{URL: address}, page.add), page.flush)
	return entries, err
}

func visitWith(ctx context.Context, cfg config.Config, src store.Source) func(page string) ([]DiscoveredEntry, error) {
	return func(page string) ([]DiscoveredEntry, error) { return listPage(ctx, cfg, src, page) }
}

// flushed passes on what is still held when a listing ended with err.
func flushed(err error, flush func() error) error {
	if flushErr := flush(); flushErr != nil && !errors.Is(flushErr, ErrStopDiscovery) {
		return flushErr
	}
	return err
}

// pageVideos passes entries on, after telling the videos of a page apart by their
// files if they have no ID.
type pageVideos struct {
	onEntry func(DiscoveredEntry) error
	visit   func(page string) ([]DiscoveredEntry, error) // lists a page once more, or nil
	failed  error                                        // of the pages that couldn't be listed once more, whose videos aren't passed on
	held    []DiscoveredEntry                            // those of the latest page so far
}

func (p *pageVideos) add(entry DiscoveredEntry) error {
	if len(p.held) > 0 && p.held[0].SourceURL != entry.SourceURL {
		if err := p.flush(); err != nil {
			return err
		}
	}
	if len(entry.Files) == 0 {
		return p.onEntry(entry)
	}
	if entry.Number == 0 {
		return p.onEntry(entry.byFile())
	}
	p.held = append(p.held, entry)
	return nil
}

func (p *pageVideos) flush() error {
	var page []DiscoveredEntry
	for _, entry := range p.held {
		isCopy := entry.Extractor == "Tagesschau" && slices.ContainsFunc(page, func(e DiscoveredEntry) bool { return e.Name == entry.Name })
		if !isCopy { // another format of the same video
			page = append(page, entry)
		}
	}
	p.held = nil
	later := page
	if p.visit != nil && len(page) > 0 {
		var err error
		if later, err = p.visit(page[0].SourceURL); len(later) == 0 {
			p.failed = errors.Join(p.failed, fmt.Errorf("list the videos of %s again: %w", page[0].SourceURL, cmp.Or(err, errNoMedia)))
			return nil
		}
	}
	lasts := lastingFiles(page, later)
	for i, entry := range page {
		entry.More = i < len(page)-1
		// Where only the parameters differ, there is no telling whether they stand
		// for the video or for the visit.
		if slices.ContainsFunc(page, func(e DiscoveredEntry) bool {
			return e.hasVideo(fileKey(entry.Files[0])) && e.Files[0] != entry.Files[0]
		}) {
			entry.Files = nil
		} else if lasts[i] {
			entry = entry.byFile()
		}
		if err := p.onEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

// lastingFiles reports which videos of a page can be known by their files, given a
// later listing of the page, and puts the addresses that both have first. Some
// sites make them for every visit. Then the later listing has files that the first
// one didn't. If it only lacks some, those couldn't be listed or are gone by now.
func lastingFiles(page, later []DiscoveredEntry) []bool {
	hasOthers := slices.ContainsFunc(later, func(other DiscoveredEntry) bool {
		return len(other.Files) > 0 && !slices.ContainsFunc(page, func(e DiscoveredEntry) bool {
			return slices.ContainsFunc(other.Files, func(address string) bool { return e.hasVideo(fileKey(address)) })
		})
	})
	lasts := make([]bool, len(page))
	for i := range page {
		var both, others []string
		for _, address := range page[i].Files {
			if slices.ContainsFunc(later, func(other DiscoveredEntry) bool { return other.hasVideo(fileKey(address)) }) {
				both = append(both, address)
			} else {
				others = append(others, address)
			}
		}
		page[i].Files, lasts[i] = append(both, others...), !hasOthers || len(both) > 0
	}
	return lasts
}

func streamYTDLP(ctx context.Context, cfg config.Config, src store.Source, target PullTarget, onEntry func(DiscoveredEntry) error) error {
	if _, err := exec.LookPath(cfg.YTDLPBin); err != nil {
		return fmt.Errorf("yt-dlp binary %q not found on PATH: %w", cfg.YTDLPBin, err)
	}
	args := []string{
		"--flat-playlist",
		"--dump-json",
		"--no-warnings",
		"--ignore-errors",
		// Without it, the videos of a channel have no date at all.
		"--extractor-args", "youtubetab:approximate_date",
	}
	args = appendCookieArgs(args, cfg, src, true)
	args = append(args, "--", target.URL)

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, cfg.YTDLPBin, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("yt-dlp stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start yt-dlp %s: %w", target.URL, err)
	}

	var (
		emitted      int
		stoppedEarly bool
		callbackErr  error
	)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		entry, ok := parseYTDLPLine(scanner.Bytes(), src.Platform, target)
		if !ok {
			continue
		}
		emitted++
		if err := onEntry(entry); err != nil {
			if errors.Is(err, ErrStopDiscovery) {
				stoppedEarly = true
			} else {
				callbackErr = err
			}
			cancel()
			break
		}
	}
	scanErr := scanner.Err()
	runErr := cmd.Wait()

	if stoppedEarly {
		return nil
	}
	if callbackErr != nil {
		return callbackErr
	}
	if emitted == 0 && strings.Contains(stderr.String(), "This channel does not have a ") {
		return nil // such as a channel without Shorts
	}
	return listingError("yt-dlp", target.URL, scanErr, runErr, stderr.String())
}

// listingError tells whether an extractor listed everything, however much it
// had already listed. With --flat-playlist, yt-dlp does not open the videos
// themselves, so a private or removed one is no error.
func listingError(tool, url string, scanErr, runErr error, stderr string) error {
	if scanErr != nil {
		return fmt.Errorf("read %s output %s: %w", tool, url, scanErr)
	}
	// ErrWaitDelay means the tool succeeded but left a child process behind.
	if runErr == nil || errors.Is(runErr, exec.ErrWaitDelay) {
		return nil
	}
	return fmt.Errorf("%s discover %s: %s", tool, url, firstNonEmpty(strings.TrimSpace(stderr), runErr.Error()))
}

type ytdlpJSON struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	WebpageURL  string  `json:"webpage_url"`
	OriginalURL string  `json:"original_url"`
	UploadDate  string  `json:"upload_date"`
	Timestamp   float64 `json:"timestamp"`
	Duration    float64 `json:"duration"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	Ext         string  `json:"ext"`
	Thumbnail   string  `json:"thumbnail"`
	Thumbnails  []struct {
		URL    string `json:"url"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	} `json:"thumbnails"`
	ExtractorKey       string `json:"extractor_key"`
	PlaylistID         any    `json:"playlist_id"` // which can be a number
	PlaylistIndex      int    `json:"playlist_index"`
	PlaylistWebpageURL string `json:"playlist_webpage_url"`

	ytdlpFormat               // the one that yt-dlp would download
	Requested   []ytdlpFormat `json:"requested_formats"` // the same, if picture and sound are apart
	Formats     []ytdlpFormat `json:"formats"`
}

type ytdlpFormat struct {
	URL         string `json:"url"`
	ManifestURL string `json:"manifest_url"` // which lists all sizes of a stream
}

// hasID reports whether a video has an ID of its site. Some extractors of yt-dlp
// name it after the last part of its address, such as "video" for every video.mp4,
// or after its position on the page.
func (rec ytdlpJSON) hasID() bool {
	switch rec.ExtractorKey {
	case "", "Generic", "HTML5MediaEmbed", "WordpressMiniAudioPlayerEmbed", "WordpressPlaylistEmbed":
		return false
	case "MDR":
		return len(rec.ID) > 3 // the addresses of many pages end in -100.html
	case "Gab", "Tagesschau":
		return rec.PlaylistID == nil || !strings.HasPrefix(rec.ID, fmt.Sprint(rec.PlaylistID)+"-")
	default:
		return true
	}
}

// number returns where the video is among those that its page lists itself,
// counting from 1. It returns 0 for any other.
func (rec ytdlpJSON) number() int {
	if rec.WebpageURL == "" || rec.WebpageURL != rec.PlaylistWebpageURL {
		return 0
	}
	return max(1, rec.PlaylistIndex)
}

// files returns the addresses of the video's file in all sizes, the best one
// first. It returns none if they are different with every visit.
func (rec ytdlpJSON) files() []string {
	var files []string
	for _, format := range slices.Concat([]ytdlpFormat{rec.ytdlpFormat}, rec.Requested, rec.Formats) {
		for _, address := range []string{format.ManifestURL, format.URL} {
			address = webAddress(address)
			u, err := url.Parse(address)
			if err != nil || strings.Trim(u.Path, "/") == "" || address == webAddress(rec.WebpageURL) || slices.Contains(files, address) {
				continue
			}
			if signed.MatchString(u.Path) || expires(u.Path) {
				return nil
			}
			files = append(files, address)
		}
	}
	return files
}

// signed matches a path that a site made for one visit, with the time and a hash.
var signed = regexp.MustCompile(`/(2[0-9]{11}/[0-9a-f]{32}|[0-9a-f]{32}/[67][0-9a-f]{7})/`)

var digits = regexp.MustCompile(`[0-9]+`)

// expires reports whether the path of a file says until when it works, as with
// /<signature>/1798157287/video.mp4. Such a path is another one with every visit.
func expires(filePath string) bool {
	return slices.ContainsFunc(digits.FindAllString(filePath, -1), func(number string) bool {
		seconds, err := strconv.ParseInt(number, 10, 64)
		until := time.Until(time.Unix(seconds, 0))
		return err == nil && len(number) == 10 && until > 0 && until < 366*24*time.Hour
	})
}

func parseYTDLPLine(raw []byte, platform string, target PullTarget) (DiscoveredEntry, bool) {
	line := bytes.TrimSpace(raw)
	if len(line) == 0 || line[0] != '{' {
		return DiscoveredEntry{}, false
	}
	var rec ytdlpJSON
	if err := json.Unmarshal(line, &rec); err != nil {
		return DiscoveredEntry{}, false
	}
	if rec.ID == "" && rec.WebpageURL == "" && rec.URL == "" {
		return DiscoveredEntry{}, false
	}

	sourceURL := firstNonEmpty(rec.WebpageURL, rec.OriginalURL, rec.URL)
	if platform == store.PlatformYouTube && rec.ID != "" {
		if sourceURL == "" || !strings.HasPrefix(sourceURL, "http") {
			if target.MediaTypeHint == store.MediaShort {
				sourceURL = "https://www.youtube.com/shorts/" + rec.ID
			} else {
				sourceURL = "https://www.youtube.com/watch?v=" + rec.ID
			}
		}
	}
	isGeneric, number := platform == store.PlatformGeneric, 0
	if isGeneric {
		number = rec.number()
	}
	canonical, link, videoID := numbered(CanonicalizeURL(platform, sourceURL), number), sourceURL, ""
	itemID, site := rec.ID, siteName(rec.ExtractorKey, canonical)
	var files []string
	if itemID == "" || isGeneric && !rec.hasID() {
		itemID, site = strings.TrimSuffix(addressHash(canonical)+"-"+rec.ID, "-"), ""
		if isGeneric {
			files = rec.files()
		}
	} else if number > 0 {
		link, videoID = pageLink(sourceURL, "id", rec.ID), rec.ID
	}

	mediaType := target.MediaTypeHint
	if strings.Contains(strings.ToLower(sourceURL), "/shorts/") || strings.Contains(strings.ToLower(canonical), "/shorts/") {
		mediaType = store.MediaShort
	}
	if mediaType == "" {
		if media.IsSupportedImageExt(rec.Ext) {
			mediaType = store.MediaImage
		} else {
			mediaType = store.MediaVideo
		}
	}

	thumbURL := rec.Thumbnail
	if thumbURL == "" && len(rec.Thumbnails) > 0 {
		best := rec.Thumbnails[0]
		for _, t := range rec.Thumbnails[1:] {
			if t.URL != "" && (t.Width*t.Height >= best.Width*best.Height || best.URL == "") {
				best = t
			}
		}
		thumbURL = best.URL
	}

	title := strings.TrimSpace(rec.Title)
	if title == "" {
		title = firstNonEmpty(rec.ID, canonical)
	}

	return DiscoveredEntry{
		Platform:        platform,
		SourceItemID:    itemID,
		VideoID:         videoID,
		Number:          number,
		Name:            rec.ID,
		Files:           files,
		PostKey:         itemID,
		SourceURL:       sourceURL,
		CanonicalURL:    canonical,
		Title:           title,
		Description:     strings.TrimSpace(rec.Description),
		MediaType:       mediaType,
		PublishedAt:     parsePublishedDate(rec.UploadDate, rec.Timestamp),
		ThumbURL:        thumbURL,
		RemoteMediaURL:  link,
		VideoURL:        rec.URL,
		Ext:             rec.Ext,
		Width:           rec.Width,
		Height:          rec.Height,
		DurationSeconds: rec.Duration,
		Extractor:       rec.ExtractorKey,
	}.withSite(site), true
}

// DiscoverGalleryDL enumerates all entries via gallery-dl.
func DiscoverGalleryDL(ctx context.Context, cfg config.Config, src store.Source, target PullTarget) ([]DiscoveredEntry, error) {
	var out []DiscoveredEntry
	err := StreamGalleryDL(ctx, cfg, src, target, func(e DiscoveredEntry) error {
		out = append(out, e)
		return nil
	})
	return out, err
}

// StreamGalleryDL streams entries line-by-line via gallery-dl JSONL output so
// items queue and job progress updates live as pages arrive. If the target uses
// a nested Dispatch extractor (emitting Message.Queue), it falls back to
// --resolve-json. If streaming exits cleanly with zero items, a fast --range 1
// resolve probe surfaces silent DataJob errors such as AuthRequired. A listing
// that broke off returns an error after its entries.
func StreamGalleryDL(ctx context.Context, cfg config.Config, src store.Source, target PullTarget, onEntry func(DiscoveredEntry) error) error {
	files := postFiles{onEntry: onEntry}
	page := pageVideos{onEntry: files.add, visit: visitWith(ctx, cfg, src)}
	err := flushed(flushed(streamGalleryDL(ctx, cfg, src, target, page.add), page.flush), files.flush)
	return errors.Join(err, page.failed)
}

// postFiles passes entries on, after telling those in a row apart that have the
// same ID. gallery-dl doesn't number the files of a post on every site, such as
// Pixiv Sketch, or gives two the same number, such as a picture and its video on
// Bilibili.
type postFiles struct {
	onEntry func(DiscoveredEntry) error
	held    []DiscoveredEntry // those with the latest ID so far
}

func (p *postFiles) add(entry DiscoveredEntry) error {
	if entry.Platform != store.PlatformGeneric {
		return p.onEntry(entry) // these sites number their files
	}
	if len(p.held) > 0 && p.held[0].SourceItemID != entry.SourceItemID {
		if err := p.flush(); err != nil {
			return err
		}
	}
	p.held = append(p.held, entry)
	return nil
}

func (p *postFiles) flush() error {
	files := p.held
	p.held = nil
	several := slices.ContainsFunc(files, func(e DiscoveredEntry) bool {
		// These IDs are of videos, and the same one can have another link each time.
		// TikTok's only comes with other files, such as its cover, if gallery-dl is
		// set to get those.
		isVideo := e.Extractor != "" || e.Site == "tiktok"
		return !isVideo && fileKey(e.RemoteMediaURL) != fileKey(files[0].RemoteMediaURL)
	})
	for _, entry := range files {
		if several {
			entry = entry.withFile(entry.RemoteMediaURL)
		}
		if err := p.onEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

func streamGalleryDL(ctx context.Context, cfg config.Config, src store.Source, target PullTarget, onEntry func(DiscoveredEntry) error) error {
	if _, err := exec.LookPath(cfg.GalleryDLBin); err != nil {
		return fmt.Errorf("gallery-dl binary %q not found on PATH: %w", cfg.GalleryDLBin, err)
	}

	args := []string{
		"--dump-json",
		"-o", "output.jsonl=true",
		"--no-download",
	}
	modules, err := writeGalleryDLModules()
	if err != nil {
		return fmt.Errorf("prepare gallery-dl: %w", err)
	}
	defer func() { _ = os.RemoveAll(modules) }()
	sources, err := json.Marshal([]any{modules, nil}) // null stands for gallery-dl's own
	if err != nil {
		return err
	}
	args = append(args, "-o", "extractor.module-sources="+string(sources))
	args = appendCookieArgs(args, cfg, src, false)
	args = append(args, "--", target.URL)

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, cfg.GalleryDLBin, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("gallery-dl stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start gallery-dl %s: %w", target.URL, err)
	}

	var (
		emitted      int
		gdlErrs      []string
		sawQueue     bool
		stoppedEarly bool
		callbackErr  error
		rawFallback  bytes.Buffer
	)

	deliver := func(entries []DiscoveredEntry) bool {
		for _, entry := range entries {
			emitted++
			if err := onEntry(entry); err != nil {
				if errors.Is(err, ErrStopDiscovery) {
					stoppedEarly = true
				} else {
					callbackErr = err
				}
				cancel()
				return false
			}
		}
		return true
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		entries, errs, queued, recognized := parseGalleryDLLine(line, src.Platform, target.URL, target.MediaTypeHint)
		if queued {
			sawQueue = true
		}
		if len(errs) > 0 {
			gdlErrs = append(gdlErrs, errs...)
		}
		if len(entries) > 0 {
			if !deliver(entries) {
				break
			}
			continue
		}
		if !recognized && emitted == 0 && len(gdlErrs) == 0 && !sawQueue && rawFallback.Len() < 2*1024*1024 {
			rawFallback.Write(line)
			rawFallback.WriteByte('\n')
		}
	}
	scanErr := scanner.Err()
	runErr := cmd.Wait()

	// Errors from before a stop count too.
	stopped := func() error {
		if callbackErr == nil && len(gdlErrs) > 0 {
			return formatGalleryDLError(cfg, src, target.URL, gdlErrs)
		}
		return callbackErr
	}
	if stoppedEarly || callbackErr != nil {
		return stopped()
	}

	// Support pretty-printed multi-line JSON arrays (for example from stubs or custom wrappers).
	if emitted == 0 && len(gdlErrs) == 0 && !sawQueue && rawFallback.Len() > 0 {
		entries, errs, queued := parseGalleryDLOutputWithHint(rawFallback.Bytes(), src.Platform, target.URL, target.MediaTypeHint)
		if queued {
			sawQueue = true
		}
		gdlErrs = append(gdlErrs, errs...)
		if !deliver(entries) {
			return stopped()
		}
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if emitted > 0 {
		if len(gdlErrs) > 0 {
			return formatGalleryDLError(cfg, src, target.URL, gdlErrs)
		}
		return listingError("gallery-dl", target.URL, scanErr, runErr, stderr.String())
	}

	// If gallery-dl emitted Message.Queue without resolving children, re-run with --resolve-json.
	if sawQueue {
		entries, err := discoverGalleryDLResolve(ctx, cfg, src, target, false)
		deliver(entries)
		return cmp.Or(callbackErr, err)
	}

	// A gallery-dl that doesn't load gallerydl/sift_report_errors.py hides errors like AuthRequired here.
	// Run a fast single-item --resolve-json probe whenever streaming exits cleanly with zero items.
	if len(gdlErrs) == 0 && runErr == nil && extractGalleryDLErrorLine(stderr.String()) == "" {
		entries, err := discoverGalleryDLResolve(ctx, cfg, src, target, true)
		deliver(entries)
		return cmp.Or(callbackErr, err)
	}

	if len(gdlErrs) > 0 {
		return formatGalleryDLError(cfg, src, target.URL, gdlErrs)
	}
	if err := listingError("gallery-dl", target.URL, scanErr, runErr, stderr.String()); err != nil {
		return err
	}
	if errLine := extractGalleryDLErrorLine(stderr.String()); errLine != "" {
		return fmt.Errorf("gallery-dl %s: %s", target.URL, errLine)
	}
	return nil
}

//go:embed gallerydl/sift_report_errors.py
var galleryDLModule []byte

// writeGalleryDLModules writes the module that makes gallery-dl report broken
// off listings to a new folder, since gallery-dl loads every module in one.
func writeGalleryDLModules() (string, error) {
	dir, err := os.MkdirTemp("", "sift-gallery-dl-*")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "sift_report_errors.py"), galleryDLModule, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// discoverGalleryDLResolve returns what it found along with any error.
func discoverGalleryDLResolve(ctx context.Context, cfg config.Config, src store.Source, target PullTarget, probeOnly bool) ([]DiscoveredEntry, error) {
	args := []string{
		"--resolve-json",
		"--no-download",
	}
	if probeOnly {
		args = append(args, "--range", "1")
	}
	if src.Platform == store.PlatformInstagram {
		args = append(args, "-o", "extractor.instagram.include=posts,reels")
	}
	args = appendCookieArgs(args, cfg, src, false)
	args = append(args, "--", target.URL)

	cmd := exec.CommandContext(ctx, cfg.GalleryDLBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	entries, gdlErrs, _ := parseGalleryDLOutputWithHint(stdout.Bytes(), src.Platform, target.URL, target.MediaTypeHint)
	if len(gdlErrs) > 0 {
		return entries, formatGalleryDLError(cfg, src, target.URL, gdlErrs)
	}
	if err := listingError("gallery-dl", target.URL, nil, runErr, stderr.String()); err != nil {
		return entries, err
	}
	if len(entries) == 0 {
		if errLine := extractGalleryDLErrorLine(stderr.String()); errLine != "" {
			return nil, fmt.Errorf("gallery-dl %s: %s", target.URL, errLine)
		}
	}
	return entries, nil
}

// NotLoggedIn starts the error of a pull that failed for want of a login.
const NotLoggedIn = "not logged in"

func formatGalleryDLError(cfg config.Config, src store.Source, targetURL string, gdlErrs []string) error {
	msg := strings.Join(gdlErrs, "; ")
	cookies := ResolveCookies(cfg, src)
	const setCookies = "edit this source to set Cookies from browser, e.g. zen or firefox, or a Cookies file"
	if said, ok := strings.CutPrefix(msg, NotLoggedIn+": "); ok {
		site := targetURL
		if u, err := url.Parse(targetURL); err == nil && u.Host != "" {
			site = strings.TrimPrefix(u.Host, "www.")
		}
		where, advice := " in "+cookies.Display, "log in there and pull again"
		switch {
		case !cookies.Active():
			where, advice = "", setCookies
		case cookies.File != "":
			where, advice = " with the cookies in "+cookies.File, "save new ones there and pull again"
		}
		return fmt.Errorf("%s to %s%s: %s (gallery-dl: %s)", NotLoggedIn, site, where, advice, said)
	}
	lower := strings.ToLower(msg)
	if !cookies.Active() && (strings.Contains(lower, "authrequired") || strings.Contains(lower, "cookie") || strings.Contains(lower, "login")) {
		msg += " (" + setCookies + ")"
	}
	return fmt.Errorf("gallery-dl %s: %s", targetURL, msg)
}

func parseGalleryDLOutput(data []byte, platform, fallbackURL string) ([]DiscoveredEntry, []string) {
	entries, errs, _ := parseGalleryDLOutputWithHint(data, platform, fallbackURL, "")
	return entries, errs
}

func parseGalleryDLOutputWithHint(data []byte, platform, fallbackURL, mediaTypeHint string) ([]DiscoveredEntry, []string, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil, false
	}

	var out []DiscoveredEntry
	var errs []string
	var sawQueue bool

	// Standard gallery-dl --resolve-json / --dump-json emits one top-level JSON array of tuples:
	// [ [2, {...}], [3, "https://...", {...}], [-1, {"error": "...", "message": "..."}] ]
	var topArray []json.RawMessage
	if err := json.Unmarshal(trimmed, &topArray); err == nil {
		if entries, eList, q, ok := parseGalleryDLTopArray(topArray, platform, fallbackURL, mediaTypeHint); ok {
			return entries, eList, q
		}
	}

	// Fallback: NDJSON lines of tuple events or metadata objects.
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		entries, eList, q, _ := parseGalleryDLLine(scanner.Bytes(), platform, fallbackURL, mediaTypeHint)
		out = append(out, entries...)
		errs = append(errs, eList...)
		if q {
			sawQueue = true
		}
	}
	return out, errs, sawQueue
}

func parseGalleryDLLine(raw []byte, platform, fallbackURL, mediaTypeHint string) (entries []DiscoveredEntry, errs []string, sawQueue bool, recognized bool) {
	line := bytes.TrimSpace(raw)
	if len(line) == 0 {
		return nil, nil, false, true
	}
	if line[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(line, &arr); err != nil {
			return nil, nil, false, false
		}
		if len(arr) == 0 {
			return nil, nil, false, true
		}
		// Distinguish top-level array of tuples ([[...], ...]) from a single tuple ([code, ...]).
		first := bytes.TrimSpace(arr[0])
		if len(first) > 0 && first[0] == '[' {
			e, errList, q, _ := parseGalleryDLTopArray(arr, platform, fallbackURL, mediaTypeHint)
			return e, errList, q, true
		}
		var code int
		if err := json.Unmarshal(first, &code); err != nil {
			return nil, nil, false, false
		}
		switch code {
		case -1:
			if msg, ok := decodeGalleryDLError(line); ok {
				return nil, []string{msg}, false, true
			}
		case 6:
			return nil, nil, true, true
		case 3:
			if entry, ok := decodeGalleryDLEvent(line, platform, fallbackURL, mediaTypeHint); ok {
				return []DiscoveredEntry{entry}, nil, false, true
			}
		}
		return nil, nil, false, true
	}
	if line[0] == '{' {
		if entry, ok := decodeGalleryDLEvent(line, platform, fallbackURL, mediaTypeHint); ok {
			return []DiscoveredEntry{entry}, nil, false, true
		}
		return nil, nil, false, true
	}
	return nil, nil, false, false
}

func parseGalleryDLTopArray(topArray []json.RawMessage, platform, fallbackURL, mediaTypeHint string) ([]DiscoveredEntry, []string, bool, bool) {
	if len(topArray) == 0 {
		return nil, nil, false, true
	}
	first := bytes.TrimSpace(topArray[0])
	if len(first) == 0 || (first[0] != '[' && first[0] != '{') {
		return nil, nil, false, false
	}
	var out []DiscoveredEntry
	var errs []string
	var sawQueue bool
	for _, elem := range topArray {
		e, errList, q, _ := parseGalleryDLLine(elem, platform, fallbackURL, mediaTypeHint)
		out = append(out, e...)
		errs = append(errs, errList...)
		if q {
			sawQueue = true
		}
	}
	return out, errs, sawQueue, true
}

// decodeGalleryDLError returns the error in an entry of gallery-dl's, starting
// with NotLoggedIn if gallerydl/sift_report_errors.py says that a login is missing.
func decodeGalleryDLError(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return "", false
	}
	var tuple []json.RawMessage
	if err := json.Unmarshal(raw, &tuple); err != nil || len(tuple) < 2 {
		return "", false
	}
	var code int
	if err := json.Unmarshal(tuple[0], &code); err != nil || code != -1 {
		return "", false
	}
	var payload struct {
		Error      string `json:"error"`
		Message    string `json:"message"`
		NeedsLogin bool   `json:"needs_login"`
	}
	if err := json.Unmarshal(tuple[1], &payload); err != nil {
		return strings.TrimSpace(string(tuple[1])), true
	}
	if payload.NeedsLogin {
		payload.Error = NotLoggedIn + ": " + payload.Error
	}
	switch {
	case payload.Error != "" && payload.Message != "":
		return payload.Error + ": " + payload.Message, true
	case payload.Message != "":
		return payload.Message, true
	case payload.Error != "":
		return payload.Error, true
	default:
		return "unknown gallery-dl error", true
	}
}

func extractGalleryDLErrorLine(stderr string) string {
	for line := range strings.SplitSeq(stderr, "\n") {
		l := strings.TrimSpace(line)
		if strings.Contains(l, "[error]") {
			return l
		}
	}
	return ""
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func decodeGalleryDLEvent(raw json.RawMessage, platform, fallbackURL, mediaTypeHint string) (DiscoveredEntry, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return DiscoveredEntry{}, false
	}

	var assetURL string
	var meta map[string]any
	info := raw // the same as meta

	if raw[0] == '[' {
		var tuple []json.RawMessage
		if err := json.Unmarshal(raw, &tuple); err != nil || len(tuple) < 3 {
			return DiscoveredEntry{}, false
		}
		var code int
		if err := json.Unmarshal(tuple[0], &code); err != nil || code != 3 {
			return DiscoveredEntry{}, false
		}
		if err := json.Unmarshal(tuple[1], &assetURL); err != nil {
			return DiscoveredEntry{}, false
		}
		var err error
		info = tuple[2]
		meta, err = decodeJSONMap(info)
		if err != nil {
			meta = map[string]any{}
		}
	} else if raw[0] == '{' {
		var err error
		meta, err = decodeJSONMap(raw)
		if err != nil {
			return DiscoveredEntry{}, false
		}
		assetURL = stringField(meta, "file_url", "media_url", "url")
	} else {
		return DiscoveredEntry{}, false
	}

	assetURL = strings.TrimSpace(assetURL)
	if assetURL == "" {
		return DiscoveredEntry{}, false
	}

	cleanAssetURL := strings.TrimPrefix(assetURL, "ytdl:")

	ext := strings.ToLower(strings.TrimPrefix(stringField(meta, "extension", "ext"), "."))
	if ext == "" {
		if u, err := url.Parse(cleanAssetURL); err == nil {
			ext = strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), "."))
		}
	}
	duration := floatField(meta, "duration")
	animated := false
	if ext == "zip" && cleanAssetURL == assetURL { // and not a page with a video
		duration = animationLength(meta)
		animated = duration > 0 && isUgoira(assetURL)
		if !animated {
			return DiscoveredEntry{}, false
		}
	}
	if isAudioOnlyExt(ext) {
		return DiscoveredEntry{}, false
	}

	oldFile := findPost(meta, cleanAssetURL)
	rawType := strings.ToLower(stringField(meta, "type"))
	mediaType := store.MediaImage
	if media.IsSupportedVideoExt(ext) || animated || rawType == "video" || rawType == "animated_gif" || strings.HasPrefix(assetURL, "ytdl:") {
		mediaType = store.MediaVideo
		if mediaTypeHint == store.MediaShort ||
			(platform == store.PlatformInstagram && strings.Contains(strings.ToLower(stringField(meta, "post_url", "subcategory")), "reel")) {
			mediaType = store.MediaShort
		}
	}

	baseID, site := stringField(meta, postIDFields...), gallerySite(meta, fallbackURL)
	key := stringField(meta, "extractor_key") // if gallery-dl found it through yt-dlp
	var video ytdlpJSON
	var files []string
	if key != "" {
		_ = json.Unmarshal(info, &video) // which leaves out what it can't read
	}
	if platform == store.PlatformGeneric {
		if key != "" && !video.hasID() {
			baseID, files = "", video.files()
		}
		isBoard := stringField(meta, "tim", "boardUri") != ""
		isRender := stringField(meta, "category") == "mgrenders"
		if isBoard || isRender || baseID == "0" {
			// On image boards, this is the ID of who posted it, and on MG Renders the
			// number of a character's picture. Tistory posts have ID 0 if their
			// address has no number.
			baseID = ""
		}
	}
	postKey := baseID
	num := intField(meta, "num", "index")
	// A story is counted among those that are online now, so its number changes.
	// It has an ID and an address of its own.
	story := ""
	if platform == store.PlatformInstagram && (rawType == "story" || rawType == "highlight") {
		if story = stringField(meta, "media_id"); story != "" {
			baseID, num = story, 0
		}
	}
	number, videoID := num, ""
	if video.number() > 0 {
		number = video.number() // one of several videos on a page
		if platform == store.PlatformGeneric && baseID != "" {
			videoID = video.ID
		}
		if videoID != "" && cleanAssetURL == video.WebpageURL {
			assetURL = pageLink(video.WebpageURL, "id", videoID)
		}
	}
	if baseID == "" {
		baseID, site = CanonicalizeURL(platform, cleanAssetURL), ""
		if number > 1 && cleanAssetURL == stringField(meta, "webpage_url") {
			baseID = fmt.Sprintf("%s#%d", baseID, number) // there is no address of the file
		}
	}
	itemID := baseID
	if num > 0 {
		itemID = fmt.Sprintf("%s_%d", baseID, num)
	}

	postURL := buildGalleryPostURL(platform, meta, baseID, cleanAssetURL, fallbackURL)
	if story != "" {
		postURL = storyURL(postURL, story)
	}
	canonical := CanonicalizeURL(platform, postURL)
	// Newgrounds counts from 0, so its first two files would have the same address.
	second := number == 1 && stringField(meta, "category") == "newgrounds"
	if (number > 1 || second) && canonical != "" {
		canonical = fmt.Sprintf("%s#%d", canonical, number)
	}

	desc := strings.TrimSpace(stringField(meta, "content", "description", "caption"))
	title := strings.TrimSpace(stringField(meta, "title"))
	if title == "" {
		title = firstLineTruncated(desc, 96)
	}
	if title == "" {
		title = fmt.Sprintf("%s %s", platform, itemID)
	}

	published := normalizeDateString(stringField(meta, "date", "post_date", "created_at"))
	thumbURL := stringField(meta, "thumbnail", "display_url", "preview_url")
	if thumbURL == "" && mediaType == store.MediaImage {
		thumbURL = cleanAssetURL
	}

	entry := DiscoveredEntry{
		Platform:        platform,
		SourceItemID:    itemID,
		VideoID:         videoID,
		Number:          video.number(),
		Name:            video.ID,
		Files:           files,
		PostKey:         postKey,
		SourceURL:       postURL,
		CanonicalURL:    canonical,
		Title:           title,
		Description:     desc,
		MediaType:       mediaType,
		PublishedAt:     published,
		ThumbURL:        thumbURL,
		RemoteMediaURL:  assetURL,
		Ext:             ext,
		Width:           intField(meta, "width"),
		Height:          intField(meta, "height"),
		DurationSeconds: duration,
		Pinned:          boolField(meta, "pinned"),
		Extractor:       key,
		OldFile:         oldFile,
	}.withSite(site)
	if site == "pholder" && stringField(meta, "gallery_id") != "" {
		// Its lists are of pictures, so those of a gallery may not be in a row.
		entry = entry.withFile(entry.RemoteMediaURL)
	}
	return entry, true
}

// findPost puts what gallery-dl says about a post to where other sites have it, if
// that isn't where sift looks. Until 0.11.11, the files of these sites had their
// address as their ID, which can be another one in every listing. findPost returns
// the part of it that stays the same.
func findPost(meta map[string]any, link string) (oldFile string) {
	link = CanonicalizeURL(store.PlatformGeneric, link)
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	file, page := u.EscapedPath(), ""
	name := path.Base(file)
	switch stringField(meta, "category") {
	case "weibo":
		status, _ := meta["status"].(map[string]any)
		meta["id"], meta["date"], meta["description"] = status["id"], status["date"], status["text_raw"]
		page = "https://weibo.com/detail/"
		name = path.Base(linkedPath(link))
	case "fikfap":
		meta["id"], meta["title"] = meta["postId"], meta["label"]
		page = "https://fikfap.com/post/"
		name = path.Base(path.Dir(file)) + "/" + name // all are called playlist.m3u8
	}
	id := stringField(meta, "id")
	if page == "" || id == "" {
		return ""
	}
	meta["post_url"] = page + id
	if path.Ext(name) != "" {
		return name
	}
	// The file has no name, but its address may be the same as before.
	if num := stringField(meta, "num"); num != "" {
		link += "_" + num
	}
	return link
}

// gallerySite names the site of a post that gallery-dl found at listing.
func gallerySite(meta map[string]any, listing string) string {
	page := stringField(meta, "post_url", "webpage_url")
	if key := stringField(meta, "extractor_key"); key != "" {
		return siteName(key, page) // found by gallery-dl through yt-dlp
	}
	// gallery-dl has a category for each site. A file can be on any host.
	category := strings.ToLower(stringField(meta, "category"))
	part := ""
	switch category { // some sites have several numberings
	case "coomer", "coomerfans", "kemono", "onlyhaven", "pawchive":
		part = stringField(meta, "service")
	case "dcinside":
		part = stringField(meta, "board")
	case "fapachi":
		part = stringField(meta, "user")
	case "fapello":
		part = stringField(meta, "model")
	case "thefap":
		part = stringField(meta, "model_id")
	case "tistory":
		part = stringField(meta, "blog")
	case "vk":
		part = nestedStringField(meta, "user", "id")
	}
	if part != "" {
		category += "/" + strings.ToLower(part)
	}
	return cmp.Or(strings.ReplaceAll(category, " ", "-"), siteHost(cmp.Or(page, listing)))
}

func isAudioOnlyExt(ext string) bool {
	switch strings.ToLower(strings.TrimPrefix(ext, ".")) {
	case "m4a", "mp3", "aac", "ogg", "opus", "wav", "flac":
		return true
	default:
		return false
	}
}

func boolField(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// postIDFields are the names gallery-dl's extractors use for the ID of a post.
var postIDFields = []string{"tweet_id", "post_shortcode", "shortcode", "media_id", "post_id", "id"}

// storyURL returns the address of one Instagram story, given the address of all
// stories of its user or highlight.
func storyURL(all, id string) string {
	if _, highlight, ok := strings.Cut(all, "/stories/highlights/"); ok {
		share := base64.URLEncoding.EncodeToString([]byte("highlight:" + strings.Trim(highlight, "/")))
		return "https://www.instagram.com/s/" + share + "?story_media_id=" + id
	}
	return strings.TrimSuffix(all, "/") + "/" + id + "/"
}

func buildGalleryPostURL(platform string, meta map[string]any, baseID, assetURL, fallbackURL string) string {
	if u := stringField(meta, "post_url", "webpage_url"); u != "" {
		return u
	}
	switch platform {
	case store.PlatformTwitter:
		author := nestedStringField(meta, "author", "name")
		if author == "" {
			author = nestedStringField(meta, "user", "name")
		}
		if author != "" && baseID != "" {
			return fmt.Sprintf("https://x.com/%s/status/%s", author, baseID)
		}
		if baseID != "" {
			return fmt.Sprintf("https://x.com/i/status/%s", baseID)
		}
	case store.PlatformInstagram:
		sc := stringField(meta, "post_shortcode", "shortcode")
		if sc != "" {
			return fmt.Sprintf("https://www.instagram.com/p/%s/", sc)
		}
	}
	if assetURL != "" {
		return assetURL
	}
	return fallbackURL
}

// Downloaded is what an extractor downloaded of one item.
type Downloaded struct {
	Path        string
	Thumb       string // may be empty
	PublishedAt string // empty if the extractor didn't say
}

// DownloadVideoYTDLP downloads a video, and its thumbnail if there is one, into
// tempDir.
func DownloadVideoYTDLP(ctx context.Context, cfg config.Config, src store.Source, video pageVideo, tempDir string) (Downloaded, error) {
	if _, err := exec.LookPath(cfg.YTDLPBin); err != nil {
		return Downloaded{}, fmt.Errorf("yt-dlp binary %q not found on PATH: %w", cfg.YTDLPBin, err)
	}
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return Downloaded{}, err
	}

	maxHeight := effectiveMaxHeight(cfg.MaxVideoHeight, src.MaxVideoHeight)
	args := []string{
		"--no-warnings",
		"--write-thumbnail",
		"--convert-thumbnails", "jpg",
		"--write-info-json", // for the date, which listings lack or only estimate
		"--no-write-playlist-metafiles",
		"--merge-output-format", "mp4",
		"-o", filepath.Join(tempDir, "%(id)s.%(ext)s"),
	}
	if maxHeight > 0 {
		args = append(args, "-f", fmt.Sprintf("bestvideo[height<=%d]+bestaudio/best[height<=%d]/best", maxHeight, maxHeight))
	}
	args = appendCookieArgs(args, cfg, src, true)

	var file Downloaded
	err := video.open(ctx, cfg, src, func(pick []string) error {
		cmd := exec.CommandContext(ctx, cfg.YTDLPBin, append(slices.Concat(args, pick), "--", video.page)...)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		if err != nil {
			return fmt.Errorf("yt-dlp download %s: %w (%s)", video.page, err, truncateText(out.String(), 400))
		}
		file, err = findDownloadedFiles(tempDir)
		return err
	})
	if err != nil {
		return Downloaded{}, err
	}
	file.PublishedAt = publishedInInfoJSON(tempDir)
	return file, nil
}

// publishedInInfoJSON returns the date in the file that --write-info-json wrote
// into dir.
func publishedInInfoJSON(dir string) string {
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".info.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		var info ytdlpJSON
		if err == nil && json.Unmarshal(data, &info) == nil {
			return parsePublishedDate(info.UploadDate, info.Timestamp)
		}
	}
	return ""
}

// pageVideo is one of the videos that yt-dlp finds at an address.
type pageVideo struct {
	page   string
	number int // where it was among them, counting from 1

	// How to know it, if there is more than its number.
	ids    []string // what yt-dlp may call it
	isPost bool     // whether these can also be what it calls all videos there
	alone  bool     // whether a video that is the only one there is it, whatever its ID or file
	name   string   // what yt-dlp called its file, which others can be called too
	file   string   // the videoFile, if that is all there is to go by

	referrer string // what its server may want to be named, if page is only its address
}

var errVideoGone = errors.New("its page doesn't have this video anymore")

// open calls run with the options that make yt-dlp take the video. run returns
// errNoMedia if yt-dlp found nothing. The video can be elsewhere on the page by
// now, so open then looks for it.
func (v pageVideo) open(ctx context.Context, cfg config.Config, src store.Source, run func(pick []string) error) error {
	err := errNoMedia
	if v.file == "" || v.alone { // yt-dlp can't look for a file by itself
		err = run(v.pick())
	}
	if !errors.Is(err, errNoMedia) || len(v.ids) == 0 && v.name == "" && v.file == "" {
		return err
	}
	if len(v.ids) > 0 || v.file != "" {
		entries, listErr := listPage(ctx, cfg, src, v.page)
		i := slices.IndexFunc(entries, func(e DiscoveredEntry) bool {
			return slices.Contains(v.ids, e.VideoID) || e.hasVideo(v.file)
		})
		if i < 0 && listErr != nil {
			return listErr
		}
		if v.alone && len(entries) == 1 && (entries[0].VideoID != "" || v.file != "") {
			i = 0 // a list of one
		}
		if i >= 0 {
			found := entries[i]
			v = pageVideo{page: v.page, number: max(1, found.Number)}
			if found.VideoID != "" {
				v.ids = []string{found.VideoID}
			} else {
				v.name = found.Name
			}
			err = run(v.pick())
		}
	}
	if errors.Is(err, errNoMedia) {
		return fmt.Errorf("%w (%w)", errVideoGone, err)
	}
	return err
}

// pick returns the options that make yt-dlp take the video at its number.
func (v pageVideo) pick() []string {
	n := strconv.Itoa(v.number)
	items, args := n, referrerArgs(v.referrer)
	filter := func(condition string) { args = append(args, "--match-filters", condition) }
	const only = "!playlist_index" // a video on a page that has no list of them
	switch {
	case len(v.ids) > 0:
		for _, id := range v.ids { // any of them
			filter("id=" + quoteForYTDLP(id))
			if v.isPost {
				filter("playlist_id=" + quoteForYTDLP(id))
			}
		}
		if v.alone {
			filter(only)
		}
	case v.name != "":
		for _, name := range []string{v.name, v.name + "-"} { // the item's ID lacks a - at the end
			filter("playlist_index=" + n + " & id=" + quoteForYTDLP(name))
		}
		if v.number == 1 {
			filter(only)
		}
	case v.file != "":
		filter(only)
	case v.number > 1:
		// yt-dlp ignores --playlist-items if it finds a single video, which would
		// not be this one.
		filter("playlist_index=" + n)
		if v.alone {
			items = "1," + n
			filter("playlist_count=1") // a list of one
			filter(only)
		}
	}
	args = append(args, "--playlist-items", items)
	if v.number == 1 && v.name == "" && (len(v.ids) == 0 || v.isPost || v.alone) {
		// It may be a video that is part of a list. The others were found in one,
		// which yt-dlp doesn't open on some sites with this.
		args = append(args, "--no-playlist")
	}
	return args
}

// quoteForYTDLP makes any text a value in --match-filters.
func quoteForYTDLP(s string) string {
	return `"` + strings.NewReplacer(`"`, `\"`, "&", `\&`).Replace(s) + `"`
}

// addressField is where gallery-dl puts the address of a file for galleryFilter.
const addressField = "sift_address"

// galleryFilter returns the condition, in Python, for the file of an item among
// all that gallery-dl finds at the address of its post.
func galleryFilter(item store.Item) string {
	// These do in Python what addressPath does.
	const address = "str(locals().get('" + addressField + "')).partition('?')[0].partition('#')[0]"
	file := addressPath(item.RemoteMediaURL)
	own := address + ".split('/', 3)[3:] == [" + quoteForPython(file) + "]"
	hasPage := item.RemoteMediaURL != "" && file != addressPath(item.SourceURL)
	switch {
	case strings.HasSuffix(item.SourceItemID, "#"+fileKey(item.RemoteMediaURL)):
		return own // its ID is that of other files too
	case !hasPage && item.RemoteMediaURL != "" && isFileURL(item.SourceURL):
		// The item has no address of its post, but gallery-dl can take that of the
		// file for the whole post, as with Pixiv. Some sites give the file another
		// folder or extension then.
		name := path.Base(file)
		return address + ".split('/')[-1].rsplit('.', 1)[0] == " + quoteForPython(strings.TrimSuffix(name, path.Ext(name)))
	}
	number := strconv.Itoa(fileNumber(item))
	const counted = "locals().get('num', locals().get('index'))"
	filter := "(" + counted + " or locals().get('playlist_index') or 1) == " + number
	// A post can bring the files of another one along, such as a quoted one, and
	// a story's video the picture that stands for it.
	post, ok := strings.CutSuffix(item.SourceItemID, "_"+number)
	fields := postIDFields
	if isStory(item) {
		post, ok, fields = item.SourceItemID, true, []string{"media_id"}
	}
	if ok && plainID.MatchString(post) {
		var id []string
		for _, field := range fields {
			id = append(id, "locals().get('"+field+"')")
		}
		if strings.HasPrefix(post, "weibo ") {
			id = []string{"status['id']"} // see findPost
		}
		// Where files have no number, the post's own ID can end like one. The ID
		// on the site is the end of the item's, see DiscoveredEntry.withSite.
		filter += " and (' " + post + "' if " + counted + " else ' " + item.SourceItemID + "').endswith(' ' + str(" + strings.Join(id, " or ") + "))"
	} else if strings.Contains(item.SourceItemID, "://") {
		// It ends with the number of the file, if that had one other than 0.
		is := "=="
		if ok {
			is = ">"
		}
		filter += " and (" + counted + " or 0) " + is + " 0"
	} else if !ok && hasPage {
		// The item had no number. A site that counts from 0 also has a file 1, and one
		// that didn't number its files can do so by now.
		filter += " and (not " + counted + " or " + own + ")"
	}
	if ids, _ := videoIDs(item); item.Platform == store.PlatformGeneric && len(ids) > 0 {
		// What gallery-dl finds through yt-dlp has an extractor_key.
		for i, id := range ids {
			ids[i] = quoteForPython(id)
		}
		filter = "str(locals().get('id')) in (" + strings.Join(ids, ", ") + ",) if locals().get('extractor_key') else " + filter
	}
	return filter
}

// quoteForPython makes any text a string in Python.
func quoteForPython(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

// addressPath returns the path of an address as it is written there. The server
// and the parameters don't count, as in fileKey.
func addressPath(address string) string {
	address, _, _ = strings.Cut(address, "?")
	address, _, _ = strings.Cut(address, "#")
	if parts := strings.SplitN(address, "/", 4); len(parts) == 4 {
		return parts[3]
	}
	return ""
}

// plainID matches an ID that can go into a filter, with or without a site. IDs
// made from an address don't match, as gallery-dl doesn't know them.
var plainID = regexp.MustCompile(`^([\w./:-]+ )?[\w -]+$`)

// DownloadMediaGalleryDL downloads the file of an item into tempDir via
// gallery-dl.
func DownloadMediaGalleryDL(ctx context.Context, cfg config.Config, src store.Source, item store.Item, tempDir string) (Downloaded, error) {
	if _, err := exec.LookPath(cfg.GalleryDLBin); err != nil {
		return Downloaded{}, fmt.Errorf("gallery-dl binary %q not found on PATH: %w", cfg.GalleryDLBin, err)
	}
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return Downloaded{}, err
	}
	args := []string{
		"-D", tempDir,
		"--filter", galleryFilter(item),
		"-o", "url-metadata=" + addressField, "-o", "metadata-url=" + addressField, // the name since 1.26.3
		"-o", "skip=enumerate", // so that another file with the same name isn't left out
	}
	var env []string // sift's own
	if isAnimation(item) {
		if _, err := exec.LookPath(cfg.FFmpegBin); err != nil {
			return Downloaded{}, fmt.Errorf("an animation needs ffmpeg to become a video, but %q was not found on PATH: %w", cfg.FFmpegBin, err)
		}
		convert, err := animationArgs(cfg, item)
		if err != nil {
			return Downloaded{}, err
		}
		args = append(args, convert...)
		// gallery-dl leaves the frames there if it is cancelled. They can't be in
		// tempDir, as not every disk can keep their times, which are how long to show them.
		frames, err := os.MkdirTemp("", "sift-")
		if err != nil {
			return Downloaded{}, err
		}
		defer func() { _ = os.RemoveAll(frames) }()
		env = append(os.Environ(), "TMPDIR="+frames)
	}
	args = appendCookieArgs(args, cfg, src, false)
	args = append(args, "--", item.SourceURL)

	cmd := exec.CommandContext(ctx, cfg.GalleryDLBin, args...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return Downloaded{}, fmt.Errorf("gallery-dl download %s: %w (%s)", item.SourceURL, err, truncateText(out.String(), 400))
	}
	if isAnimation(item) {
		return animationVideo(tempDir, out.String())
	}
	return onlyDownloadedFile(tempDir, item.MediaType)
}

// downloadStall is how long a server may send nothing before its download is
// given up. There is no limit on the whole download, since a long video can
// take a while.
var downloadStall = time.Minute

var errStalled = errors.New("the server stopped sending")

// stallReader puts off its timer whenever something arrives.
type stallReader struct {
	io.Reader
	timer *time.Timer
}

func (r stallReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(downloadStall)
	}
	return n, err
}

const userAgent = "sift/0.1"

var errNotMedia = errors.New("the site sent something else than a picture or video")

// notMedia reports whether an answer is a ZIP file, or a web page or a message in
// place of the file, as some sites send for an expired link instead of an error.
// contentType can be missing or wrong, so it takes head, the start of the answer,
// to tell: no picture or video that sift supports is text. ext is that of the
// file.
func notMedia(head []byte, contentType, ext string) bool {
	found, root := http.DetectContentType(head), rootElement(head)
	isMedia := media.IsSupportedImageExt(ext) || media.IsSupportedVideoExt(ext)
	if len(head) > 0 && !strings.HasPrefix(found, "text/") || root == "svg" {
		return isMedia && found == "application/zip"
	}
	// Other files that come with a post can be text, but not empty or a page.
	return isMedia || len(head) == 0 ||
		root == "html" || strings.HasPrefix(found, "text/html") || strings.Contains(strings.ToLower(contentType), "html")
}

// rootElement returns the first element of a web page or an SVG, the one kind of
// picture that is text. It returns "" for anything else.
func rootElement(head []byte) string {
	doc := xml.NewDecoder(bytes.NewReader(head))
	doc.Strict = false
	doc.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	for {
		token, err := doc.Token()
		if err != nil {
			return ""
		}
		if element, ok := token.(xml.StartElement); ok {
			return strings.ToLower(element.Name.Local)
		}
	}
}

// savedNotMedia is notMedia for a file on disk.
func savedNotMedia(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head, _ := bufio.NewReader(f).Peek(4096)
	return notMedia(head, "", filepath.Ext(file))
}

// DownloadDirect fetches rawURL over HTTP(S) into dstPath with a size limit. It
// saves nothing, and returns errNotMedia, if a web page comes instead.
func DownloadDirect(ctx context.Context, rawURL, dstPath, referer string, maxBytes int64) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(downloadStall, func() { cancel(errStalled) })
	defer timer.Stop()

	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("unsupported download URL %q", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", referer)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", rawURL, cmp.Or(context.Cause(ctx), err))
	}
	defer func() { _ = resp.Body.Close() }()
	timer.Reset(downloadStall)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fetch %s: HTTP %d", rawURL, resp.StatusCode)
	}
	body := bufio.NewReader(stallReader{resp.Body, timer})
	head, err := body.Peek(body.Size())
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("fetch %s: %w", rawURL, cmp.Or(context.Cause(ctx), err))
	}
	if notMedia(head, resp.Header.Get("Content-Type"), filepath.Ext(dstPath)) {
		return fmt.Errorf("fetch %s: %w", rawURL, errNotMedia)
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".sift-dl-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	limited := io.LimitReader(body, maxBytes+1)
	n, err := io.Copy(tmp, limited)
	if err != nil {
		cleanup()
		return fmt.Errorf("write %s: %w", dstPath, cmp.Or(context.Cause(ctx), err))
	}
	if n > maxBytes {
		cleanup()
		return fmt.Errorf("file exceeds maximum size (%d bytes)", maxBytes)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

var (
	errNoMedia      = errors.New("no supported media file found in extractor output")
	errSeveralFiles = errors.New("gallery-dl saved several files for it")
)

// findDownloadedFiles returns the video or picture that yt-dlp saved. It can
// leave other formats of a video and its thumbnail next to it.
func findDownloadedFiles(dir string) (Downloaded, error) {
	videos, images, err := savedMedia(dir)
	if err != nil {
		return Downloaded{}, err
	}
	if len(videos) > 0 {
		file := Downloaded{Path: videos[0]}
		if len(images) > 0 {
			file.Thumb = images[0]
		}
		return file, nil
	}
	if len(images) > 0 {
		return Downloaded{Path: images[0]}, nil
	}
	return Downloaded{}, errNoMedia
}

// onlyDownloadedFile returns the file that gallery-dl saved for an item. If there
// are several, it returns errSeveralFiles instead of picking one, unless they are
// copies. A video can come with a picture that stands for it.
func onlyDownloadedFile(dir, mediaType string) (Downloaded, error) {
	videos, images, err := savedMedia(dir)
	if err != nil {
		return Downloaded{}, err
	}
	own, other := videos, images
	if mediaType == store.MediaImage {
		own, other = images, videos
	}
	if len(own) == 0 {
		own, other = other, nil // the listing can be wrong about what it is
	}
	if len(own) == 0 {
		return Downloaded{}, errNoMedia
	}
	if len(own) > 1 {
		content, err := media.FileSHA256(own[0])
		if err != nil {
			return Downloaded{}, err
		}
		for _, file := range own[1:] {
			if other, err := media.FileSHA256(file); err != nil || other != content {
				return Downloaded{}, errSeveralFiles
			}
		}
	}
	file := Downloaded{Path: own[0]}
	if mediaType != store.MediaImage && len(other) == 1 {
		file.Thumb = other[0]
	}
	return file, nil
}

// savedMedia returns the videos and pictures that a tool saved in a folder, the
// largest first.
func savedMedia(dir string) (videos, images []string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	size := map[string]int64{}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if info, err := e.Info(); err == nil {
			size[full] = info.Size()
		}
		switch ext := filepath.Ext(e.Name()); {
		case media.IsSupportedVideoExt(ext):
			videos = append(videos, full)
		case media.IsSupportedImageExt(ext):
			images = append(images, full)
		}
	}
	bySize := func(a, b string) int { return cmp.Compare(size[b], size[a]) }
	slices.SortStableFunc(videos, bySize)
	slices.SortStableFunc(images, bySize)
	return videos, images, nil
}

func appendCookieArgs(args []string, cfg config.Config, src store.Source, isYTDLP bool) []string {
	return append(args, ResolveCookies(cfg, src).Args(isYTDLP)...)
}

func effectiveMaxHeight(globalMax, sourceMax int) int {
	if sourceMax < 0 {
		return 0 // explicit "best available"
	}
	if sourceMax > 0 {
		return sourceMax
	}
	return globalMax
}

func parsePublishedDate(uploadDate string, timestamp float64) string {
	if timestamp > 0 {
		return time.Unix(int64(timestamp), 0).UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse("20060102", strings.TrimSpace(uploadDate)); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

func normalizeDateString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return strings.TrimSpace(t)
			}
		case json.Number:
			if s := strings.TrimSpace(t.String()); s != "" {
				return s
			}
		case float64:
			return strconv.FormatInt(int64(t), 10)
		case int64:
			return strconv.FormatInt(t, 10)
		}
	}
	return ""
}

func nestedStringField(m map[string]any, parent, child string) string {
	sub, ok := m[parent].(map[string]any)
	if !ok {
		return ""
	}
	return stringField(sub, child)
}

func intField(m map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case json.Number:
			if n, err := t.Int64(); err == nil {
				return int(n)
			}
			if f, err := t.Float64(); err == nil {
				return int(f)
			}
		case float64:
			return int(t)
		case int:
			return t
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
				return n
			}
		}
	}
	return 0
}

func floatField(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case json.Number:
			if f, err := t.Float64(); err == nil {
				return f
			}
		case float64:
			return t
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
				return f
			}
		}
	}
	return 0
}

func firstLineTruncated(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return truncateText(s, maxLen)
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxLen || maxLen <= 3 {
		return s
	}
	return strings.TrimSpace(string(runes[:maxLen-3])) + "..."
}
