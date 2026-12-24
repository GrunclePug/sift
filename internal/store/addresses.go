package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/grunclepug/sift/internal/media"
)

// restoreAddresses is the part of migration 6 that SQL can't do. Until 0.11.1,
// sift dropped parameters such as s from the address of every site, not only of
// those that use them for tracking. The dropped ones are still in source_url.
func restoreAddresses(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"items", "rejected_sources"} {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, source_item_id, source_url, canonical_url, media_type, platform = ? AND remote_media_url = ''
			FROM `+table, PlatformGeneric)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		type change struct {
			row                     int64
			itemID, canonical, link string
		}
		var changes []change
		for rows.Next() {
			var c change
			var source, mediaType string
			var noLink bool
			if err := rows.Scan(&c.row, &c.itemID, &source, &c.canonical, &mediaType, &noLink); err != nil {
				return err
			}
			if noLink {
				c.link = lostLink(c.itemID, source, c.canonical, mediaType)
			}
			itemID, canonical := restoreAddress(c.itemID, source, c.canonical)
			if c.link != "" || canonical != c.canonical {
				c.itemID, c.canonical = itemID, canonical
				changes = append(changes, c)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range changes {
			// Sift must start even if the new ID is taken.
			if _, err := tx.ExecContext(ctx, `
				UPDATE OR IGNORE `+table+` SET source_item_id = ?, canonical_url = ?, remote_media_url = COALESCE(NULLIF(?, ''), remote_media_url)
				WHERE id = ?`, c.itemID, c.canonical, c.link, c.row); err != nil {
				return fmt.Errorf("restore address in %s: %w", table, err)
			}
		}
	}
	return nil
}

// restoreAddress returns the ID and the canonical address that an item saved
// from the address source should have.
func restoreAddress(itemID, source, canonical string) (newID, full string) {
	short, long := addressIn0111(source)
	number, ok := strings.CutPrefix(canonical, short) // the number of the file, if it isn't the first
	if short == long || !ok || number != "" && number[0] != '#' {
		return itemID, canonical
	}
	full = long + number
	// Items without an ID of their own got one made from the address.
	if rest, ok := strings.CutPrefix(itemID, addressHash(canonical)); ok && (rest == "" || rest[0] == '-') {
		return addressHash(full) + rest, full
	}
	if rest, ok := strings.CutPrefix(itemID, short); ok && (rest == "" || rest[0] == '_') {
		return long + rest, full
	}
	return itemID, full
}

// lostLink returns the media link of an item on a site sift doesn't know, if it
// can't be downloaded without. Copies rejected on arrival were saved without
// theirs, and so were items restored from them. It returns "" if there is no
// telling what the link was.
func lostLink(itemID, source, canonical, mediaType string) string {
	short, _ := addressIn0111(source)
	number, later := strings.CutPrefix(canonical, short+"#")
	if !later {
		number = "1"
	}
	if strings.HasSuffix(itemID, "_"+number) {
		// Found by gallery-dl. If it gave no address of a post, source is the file.
		if u, err := url.Parse(source); err == nil && (media.IsSupportedImageExt(path.Ext(u.Path)) || media.IsSupportedVideoExt(path.Ext(u.Path))) {
			return source
		}
		return ""
	}
	if later && mediaType != MediaImage {
		return source // yt-dlp's link to each video of a page is the page
	}
	return ""
}

// addressIn0111 returns the canonical form of an address in sift 0.11.1, and
// the one it should have had. They only differ on sites sift doesn't know.
func addressIn0111(source string) (short, long string) {
	u, err := url.Parse(strings.TrimSpace(source))
	if err != nil {
		return source, source
	}
	host := strings.ToLower(u.Hostname())
	for _, known := range []string{"youtube.com", "youtu.be", "twitter.com", "x.com", "instagram.com"} {
		if host == known || strings.HasSuffix(host, "."+known) {
			return source, source
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	q := u.Query()
	drop := func(names ...string) string {
		for key := range q {
			if lk := strings.ToLower(key); strings.HasPrefix(lk, "utm_") || slices.Contains(names, lk) {
				q.Del(key)
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	long = drop("igsh", "igshid", "ref_src", "ref_url")
	short = drop("s", "t", "si", "pp", "feature")
	return short, long
}

func addressHash(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:6])
}
