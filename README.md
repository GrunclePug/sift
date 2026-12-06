# sift

A self-hosted creator media archiver with an approval queue, persistent rejection memory, searchable web library, and a native Mixed-Media-Spatial-Renderer API.

## Overview

sift pulls content across creator channels and social feeds (YouTube videos and Shorts independently, Twitter/X images and videos, Instagram photos and reels, and generic URLs), routes every discovered item through an approval queue, and permanently remembers rejected source IDs and URLs so they are never pulled again. Approved media is organized on disk, browsable and filterable by creator, platform, type, and category in the web UI, and served directly over HTTP to [Mixed-Media-Spatial-Renderer](https://github.com/poipoi300/Mixed-Media-Spatial-Renderer) for 3D exploration. It ships as a single static Go binary with all web assets and SQL migrations embedded.

## Features

* **Multi-platform creator sources**: attach YouTube channels (with independent toggles for regular Videos and Shorts), Twitter/X handles, Instagram profiles (streaming `/posts/` and `/reels/` live), or generic URLs to each creator. Repeat pulls run incrementally and stop early once caught up, with an explicit **Full Rescan** option when a full historical walk is needed.
* **Hybrid approval queue**: videos enter the queue with metadata and cached thumbnails and download full media only when approved (with an optional per-source toggle to stage videos upfront), while images stage immediately so expiring social CDN links do not break offline review.
* **Direct-review chunked approval queue**: pending items are grouped by source & media type (YouTube Shorts, X Images, Instagram Reels, etc.) and by category, with a full-viewport inline Review Deck (`j`/`k` move, `a` approve, `r` reject, `Space` play/pause, `m` mute) so you triage without opening or closing preview modals.
* **Unified side-by-side duplicate & similarity review**: exact byte duplicates auto-skip during pulls, while perceptual duplicates (and optional visually similar items from an on-demand Library scan) live in a dedicated `/duplicates` workspace showing both copies side-by-side with highlighted resolutions, **Keep Left / Keep Both / Keep Right** (`1`/`2`/`3`), and permanent **Keep Both** dismissal memory.
* **Persistent rejection memory & chunked deny-list review**: rejecting an item deletes local files and records its canonical platform ID, normalized URL, and media fingerprint in SQLite so future pulls skip it before downloading or flag cross-posts. Browse rejected items by source/type chunk (e.g. Instagram Images) in a Review Deck with zero-disk on-demand previews and one-key **Approve to Library** (`a`).
* **Filterable media library**: search approved items by title, description, creator, platform, content type, and multiple categories, with inline HTML5 video playback and range streaming.
* **Mixed-Media-Spatial-Renderer API**: built-in HTTP server implementing `GET /health`, `POST /catalog/stream`, `POST /projection`, and `POST /viewport`, with server-described 3D layouts (Folders, Creator x Timeline, Grid, Sphere), live filters, and optional path-prefix mapping for shared network mounts.
* **Single static binary**: pure Go (`CGO_ENABLED=0`) with embedded `templ` views, vendored htmx 4.0.2, compiled Tailwind CSS, and pure-Go SQLite (`modernc.org/sqlite`) with separate reader and writer pools.

## Installation

### Requirements

* Go 1.27 and Make
* `yt-dlp` on `PATH` (for YouTube videos/Shorts and video downloads)
* `gallery-dl` on `PATH` (for Twitter/X and Instagram photos/videos)
* `ffmpeg` and `ffprobe` on `PATH` (for video merging, metadata probing, and poster thumbnails)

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

To browse approved media in 3D with [Mixed-Media-Spatial-Renderer](https://github.com/poipoi300/Mixed-Media-Spatial-Renderer), point `spatial_viewer` at sift's Spatial API port:

```sh
spatial_viewer --api http://127.0.0.1:8766 --session-vram-budget-mib 6144
```

### Configuration

| Variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `ADDR` | `-addr` | `127.0.0.1:8096` | Web UI listen address |
| `SPATIAL_ADDR` | `-spatial-addr` | `127.0.0.1:8766` | Mixed-Media-Spatial-Renderer API listen address (`off` to disable) |
| `SPATIAL_SESSION` | | `true` | Advertise `session_viewport` + `rootless` for zero-config startup and live catalog updates |
| `SPATIAL_PATH_PREFIX` | | | Replaces `MEDIA_DIR` in paths sent to the Spatial Viewer (for example `/mnt/share/sift`) |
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
| `COOKIES_FROM_BROWSER` | `-cookies-from-browser` | `auto` | Browser session for cookies (`auto` detects local Zen/Firefox, or `zen`, `firefox`, `chrome`, `none`) |
| `LOG_LEVEL` | | `info` | Structured stderr log level (`debug`, `info`, `warn`, `error`) |
| | `-env` | `.env` | Optional `.env` file to load before reading environment variables |
| | `-version` | | Print version and exit |

## Hybrid Queue and Rejection Memory

* **Images** (Twitter/X photos, Instagram images) download straight into `MEDIA_DIR/staging/` during pulls so triage previews remain available even if remote CDN URLs expire. Approving moves the file into `MEDIA_DIR/library/<creator>/<platform>/<type>/`.
* **Videos and Shorts** pull metadata and cached thumbnails into `MEDIA_DIR/thumbs/` by default. Approving dispatches a background download job into `MEDIA_DIR/library/`; sources can also opt into `Stage full videos before approval` when offline video playback is preferred during triage.
* **Rejected items** delete any staged or cached files and write a persistent entry to `rejected_sources` keyed by `(platform, source_item_id)` plus canonical URL. Future pulls skip matching entries before downloading anything, even if the creator or source is deleted and recreated.

## Spatial Viewer Integration

sift implements the Mixed-Media-Spatial-Renderer HTTP contract on `SPATIAL_ADDR`:

* **Rootless session mode (`SPATIAL_SESSION=true`)**: `spatial_viewer` loads the approved catalog immediately on launch without choosing folders, and receives refreshed snapshots automatically when items are approved, removed, or re-categorized in the web UI.
* **Finite mode (`SPATIAL_SESSION=false`)**: returns a single complete snapshot per `/catalog/stream` request without session VRAM caps.
* **In-viewer controls**: switch between `Folders (Creator / Platform / Type)`, `Creator x Timeline`, `Flat Wall Grid`, and `Sphere`; toggle folder grouping (`auto`, `creator`, `category`, `platform`, `month`, or expanded); filter by creator, platform, content type, category, or search text; and adjust cube spacing.
* **Remote media mounts**: because `spatial_viewer` opens media from local filesystem paths, set `SPATIAL_PATH_PREFIX` when sift writes to a shared storage path that is mounted at a different location on the workstation running the viewer.

## Development

```sh
make run        # generate assets and run locally as version dev
make test       # run tests with race detector
make lint       # run go vet and staticcheck
make build      # generate assets and build static bin/sift
make ci         # run fmt-check, lint, test, build, and govulncheck
make clean      # remove bin/ and generated assets
```

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
