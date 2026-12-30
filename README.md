# sift

A self-hosted creator media archiver with an approval queue, persistent rejection memory, and a searchable library. It runs as a [Mixed-Media-Spatial-Renderer](https://github.com/poipoi300/Mixed-Media-Spatial-Renderer) plugin or on its own.

## Overview

sift pulls content across creator channels and social feeds (YouTube videos and Shorts independently, Twitter/X images and videos, Instagram photos and reels, and generic URLs), routes every discovered item through an approval queue, and permanently remembers rejected source IDs and URLs so they are never pulled again. Approved media is organized on disk, browsable and filterable by creator, platform, type, and category in the web UI. As a [Mixed-Media-Spatial-Renderer](https://github.com/poipoi300/Mixed-Media-Spatial-Renderer) plugin, sift also shows the library and the queue in the 3D viewer, with a panel to manage all of it there. It ships as a single static Go binary with all web assets and SQL migrations embedded.

## Features

* **Multi-platform creator sources**: attach YouTube channels (with independent toggles for regular Videos and Shorts), Twitter/X handles, Instagram profiles (streaming `/posts/` and `/reels/` live), or generic URLs to each creator. Repeat pulls run incrementally and stop early once caught up, with an explicit **Full Rescan** option when a full historical walk is needed. A pull that breaks off partway is marked incomplete, and the next one checks every post again.
* **Hybrid approval queue**: videos enter the queue with metadata and cached thumbnails and download full media only when approved (with an optional per-source toggle to stage videos upfront), while images stage immediately so expiring social CDN links do not break offline review. Animations on Pixiv become videos that already play in the queue.
* **Direct-review chunked approval queue**: pending items are grouped by source & media type (YouTube Shorts, X Images, Instagram Reels, etc.) and by category, with a full-viewport inline Review Deck (`j`/`k` move, `a` approve, `r` reject, `Space` play/pause, `m` mute) so you triage without opening or closing preview modals.
* **Unified side-by-side duplicate & similarity review**: exact byte duplicates auto-skip during pulls, while perceptual duplicates (and optional visually similar items from an on-demand Library scan) live in a dedicated `/duplicates` workspace showing both copies side-by-side with highlighted resolutions, **Keep Left / Keep Both / Keep Right** (`1`/`2`/`3`), and permanent **Keep Both** dismissal memory.
* **Persistent rejection memory & chunked deny-list review**: rejecting an item deletes local files and records its canonical platform ID, normalized URL, and media fingerprint in SQLite so future pulls skip it before downloading or flag cross-posts. Browse rejected items by source/type chunk (e.g. Instagram Images) in a Review Deck with zero-disk on-demand previews and one-key **Approve to Library** (`a`).
* **Filterable media library**: search approved items by title, description, creator, platform, content type, and multiple categories, with inline HTML5 video playback and range streaming.
* **3D viewer plugin**: browse the library and the approval queue in Mixed-Media-Spatial-Renderer, play queued videos before approving them, and approve or reject from the right-click menu or sift's panel. Decide on duplicates and restore rejected items with the pictures in front of you. The panel also manages creators, sources, categories and the library, and shows what sift is doing, so you don't need the web UI. Changes appear in the scene as they happen.
* **Single static binary**: pure Go (`CGO_ENABLED=0`) with embedded `templ` views, vendored htmx 4.0.2, compiled Tailwind CSS, and pure-Go SQLite (`modernc.org/sqlite`) with separate reader and writer pools.

## Installation

### Requirements

* Go 1.27 and Make
* `yt-dlp` on `PATH` (for YouTube videos/Shorts and video downloads)
* `gallery-dl` on `PATH` (for Twitter/X and Instagram photos/videos)
* `ffmpeg` and `ffprobe` on `PATH` (for video merging, animations, metadata probing, and poster thumbnails)

### Build

```sh
git clone https://github.com/grunclepug/sift.git
cd sift
make build
sudo make install    # optional
```

## Usage

Copy `.env.example` to `.env`, adjust paths or tool locations as needed, and start sift:

```sh
cp .env.example .env
make run
```

Open `http://127.0.0.1:8096` to add creators, attach sources, pull content, and triage the approval queue.

### As a viewer plugin

Build sift, then start Mixed-Media-Spatial-Renderer from its own checkout with sift as a plugin:

```sh
python3 scripts/launch_viewer.py host --path-plugin /path/to/sift
```

Add the **Sift library** source in the viewer. See [Viewer Plugin](#viewer-plugin) for what it offers.

### Configuration

| Variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `ADDR` | `-addr` | `127.0.0.1:8096` | Web UI listen address. On a local one, sift only answers to `localhost` and local IP addresses. To reach it under another name through a proxy, set `SIFT_USER` and `SIFT_PASSWORD` |
| `DB_PATH` | `-db` | `data/sift.db` | SQLite database file path |
| `MEDIA_DIR` | `-media-dir` | `data/media` | Root directory for staged files, approved library files, and thumbnails |
| `SIFT_USER` | | | Optional HTTP Basic Auth username for the web UI (requires `SIFT_PASSWORD`) |
| `SIFT_PASSWORD` | | | Optional HTTP Basic Auth password for the web UI (requires `SIFT_USER`) |
| `WORKERS` | | `2` | Concurrent background pull and download workers (`1` to `16`) |
| `MAX_VIDEO_HEIGHT` | | `1080` | Default maximum video height in pixels (`0` for best available) |
| `YTDLP_BIN` | | `yt-dlp` | Path or name of the `yt-dlp` executable |
| `GALLERYDL_BIN` | | `gallery-dl` | Path or name of the `gallery-dl` executable |
| `FFMPEG_BIN` | | `ffmpeg` | Path or name of the `ffmpeg` executable |
| `FFPROBE_BIN` | | `ffprobe` | Path or name of the `ffprobe` executable |
| `COOKIES_FILE` | | | Optional Netscape-format cookies file passed to extractors |
| `COOKIES_FROM_BROWSER` | `-cookies-from-browser` | `auto` | Browser session for cookies (`auto` detects local Zen/Firefox, or `zen`, `firefox`, `chrome`, `none`). `zen:<profile>` picks a profile by its name or folder. If both `~/.zen` and `~/.config/zen` have it, the one used last counts. After you log in to a site, a pull may not see that for a few minutes, or until you restart the browser |
| `LOG_LEVEL` | | `info` | Structured stderr log level (`debug`, `info`, `warn`, `error`) |
| | `-env` | `.env` | Optional `.env` file to load before reading environment variables |
| | `-version` | | Print version and exit |

## Hybrid Queue and Rejection Memory

* **Images** (Twitter/X photos, Instagram images) download straight into `MEDIA_DIR/staging/` during pulls so triage previews remain available even if remote CDN URLs expire. Approving moves the file into `MEDIA_DIR/library/<creator>/<platform>/<type>/`.
* **Videos and Shorts** pull metadata and cached thumbnails into `MEDIA_DIR/thumbs/` by default. Approving dispatches a background download job into `MEDIA_DIR/library/`; sources can also opt into `Stage full videos before approval` when offline video playback is preferred during triage.
* **Animations on Pixiv** come as a ZIP file with a picture for each frame. During the pull, sift lets `gallery-dl` and `ffmpeg` (with its `libx264` encoder) make a video of it that shows every frame for as long as Pixiv does. Only sources that include videos get them. Other ZIP files that come with a post are left out, as audio files are. Older versions of sift queued ZIP files as pictures. Those stay where they are, but can't be approved anymore.
* **Rejected items** delete any staged or cached files and write a persistent entry to `rejected_sources` keyed by `(platform, source_item_id)` plus canonical URL. On sites without a platform of their own, the ID starts with the site, since two sites can use the same number. If several files of a post would have the same ID, each one's ends with a hash of its address. Future pulls skip matching entries before downloading anything, even if the creator or source is deleted and recreated.

## Viewer Plugin

Mixed-Media-Spatial-Renderer starts sift itself and stops it on exit. Pulls and downloads run only while the viewer or a standalone sift is open. Downloads it cuts short resume at the next start, and an interrupted source gets a full pull next time.

* **One library**: both modes read `.env` and `data/` in the sift directory. Only one sift can use a library at a time. If a standalone sift is running, the plugin waits for it to close.
* **Source**: **Sift library** shows approved media. **Include the review queue** adds what waits for review, on by default. Queued videos stream from their site until approved.
* **Layout**: choose **sift** in the Catalog panel, under **Layout**. What needs a decision then stands in front: the review queue, or the items the panel is about. The library is on a shelf below, in one folder for each creator and kind of media.
* **Other layouts**: the Dimensions layout can use sift's fields as axes: `sift.creator`, `sift.platform`, `sift.type`, `sift.status`, `sift.category`, `sift.duplicate` and `sift.error`, along with date, size and duration. With `sift.status` as an axis, what waits for review stands apart from the library. The Folders shape groups items by creator, platform and type.
* **Right-click menu**: **Approve** and **Reject** for queued items, **Restore to the library** and **Let pulls find it again** for rejected ones, **Open source page**, and **Open in sift**. Reject never touches approved media.
* **Panel**, on the right of the screen:
  * **Review** shows how much waits for review and what is running. **Approve** and **Reject** act on up to 64 selected items, **Approve by kind** takes, for example, all YouTube Shorts at once or tries failed downloads again, and **Pull all** checks every source for new media.
  * **Duplicates** goes through the pairs one by one, with both copies side by side in the scene. Keep one or both, or reject both. Keeping one deletes the other copy's file, so it asks for a second click. **All duplicates** scans for more, rejects every queued copy of what you have at once, and dismisses the pairs that only look similar.
  * **Rejected** shows up to 24 rejected items at a time in the scene, to restore them or let pulls find them again. sift gets their pictures from their sites and deletes them when the viewer closes. Items whose picture is gone show their title. Copies you decided against are listed on request.
  * **Go to them**, on both pages, moves the camera to the items. It needs the **sift** layout.
  * **Library** lists the categories, to add, rename or delete them. Select up to 64 items and press **Edit** there or on **Review** to sort them into categories or delete them from the library. Deleting asks for a second click. The items then stand under **Rejected**, or a later pull can get them again if you switch that off.
  * **Creators** adds, edits and deletes creators and their sources, and pulls one of them. **Save link** gets a single video or post for a creator; with only one creator, the form is on **Review** too. Next to a source stands what went wrong with its last pull: **pull errors**, **not logged in**, or **pull interrupted** if sift closed before it was done. **Categories**, under **Edit**, chooses what new items of a creator start with. Deleting a creator deletes their files too, so it asks for a second click.
  * **Jobs** lists what sift is doing and did lately, with the errors, and says which of the external tools and cookies it found.
* **Web UI**: it stays available at `ADDR`, and **Open sift** in the right-click menu opens it. You need it only to choose the color of a category.

## Development

```sh
make run        # generate assets and run locally as version dev
make test       # run tests with race detector
make lint       # run go vet and staticcheck
make build      # generate assets and build static bin/sift
make ci         # run fmt-check, lint, test, build, and govulncheck
make clean      # remove bin/ and generated assets
```

The viewer panel in `panel/` is Rust, committed as built. After changing it, with `rustup` installed:

```sh
make panel-check   # check formatting, lint and test
make panel         # rebuild panel.wasm and update the manifest
```

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
