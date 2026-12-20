// Package ytmusic searches YouTube Music for albums through the same
// (undocumented) InnerTube endpoint the music.youtube.com web client uses.
//
// The response layout is not a stable API. The parser walks the JSON for
// result renderers instead of following fixed paths, and skips any item it
// cannot read, so a layout change degrades to fewer (or no) results rather
// than a panic. If search stops returning anything, check clientVersion and
// the renderer field names below first.
package ytmusic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultEndpoint = "https://music.youtube.com/youtubei/v1/search?prettyPrint=false"
	// clientVersion is the WEB_REMIX version sent with every request. YouTube
	// accepts old versions for a long time, but it may need bumping eventually.
	clientVersion = "1.20241211.01.00"
	// albumsFilter is the search "params" value for the Albums filter chip.
	albumsFilter = "EgWKAQIYAWoMEA4QChADEAQQCRAF"
	maxResults   = 20
	// thumbMinWidth picks the smallest cover at least this wide: the UI shows
	// covers at 48px, so this is enough for 2x screens without fetching 544px.
	thumbMinWidth = 96
)

// Album is one search result. URL is queueable as-is: yt-dlp redirects
// music.youtube.com/browse/MPREb_… to the album's OLAK5uy_ playlist.
type Album struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	Year      string `json:"year"`
	Kind      string `json:"kind"`
	Thumbnail string `json:"thumbnail"`
	URL       string `json:"url"`
}

type Client struct {
	http     *http.Client
	endpoint string
}

func New() *Client {
	return &Client{http: &http.Client{Timeout: 10 * time.Second}, endpoint: defaultEndpoint}
}

// SearchAlbums returns up to maxResults albums (including singles and EPs)
// matching query. An answer with no results is an empty slice, not an error.
func (c *Client) SearchAlbums(ctx context.Context, query string) ([]Album, error) {
	body, err := json.Marshal(map[string]any{
		"context": map[string]any{
			"client": map[string]any{
				"clientName":    "WEB_REMIX",
				"clientVersion": clientVersion,
				"hl":            "en",
			},
		},
		"query":  query,
		"params": albumsFilter,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://music.youtube.com")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("youtube music returned %s", resp.Status)
	}
	var doc any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode search response: %w", err)
	}
	return parseAlbums(doc), nil
}

// parseAlbums collects every album renderer in doc, in document order.
func parseAlbums(doc any) []Album {
	albums := []Album{}
	seen := map[string]bool{}
	walk(doc, func(item map[string]any) bool {
		a, ok := parseItem(item)
		if ok && !seen[a.ID] {
			seen[a.ID] = true
			albums = append(albums, a)
		}
		return len(albums) < maxResults
	})
	return albums
}

// walk calls fn for every musicResponsiveListItemRenderer under v; it stops
// early once fn returns false. It reports whether to keep going.
func walk(v any, fn func(map[string]any) bool) bool {
	switch t := v.(type) {
	case map[string]any:
		if item, ok := t["musicResponsiveListItemRenderer"].(map[string]any); ok {
			return fn(item)
		}
		for _, child := range t {
			if !walk(child, fn) {
				return false
			}
		}
	case []any:
		for _, child := range t {
			if !walk(child, fn) {
				return false
			}
		}
	}
	return true
}

func parseItem(item map[string]any) (Album, bool) {
	id := str(dig(item, "navigationEndpoint", "browseEndpoint", "browseId"))
	if !strings.HasPrefix(id, "MPREb_") {
		return Album{}, false
	}
	cols := list(item["flexColumns"])
	if len(cols) < 2 {
		return Album{}, false
	}
	title := strings.TrimSpace(runsText(cols[0]))
	if title == "" {
		return Album{}, false
	}
	a := Album{
		ID:        id,
		Title:     title,
		Thumbnail: pickThumb(list(dig(item, "thumbnail", "musicThumbnailRenderer", "thumbnail", "thumbnails"))),
		URL:       "https://music.youtube.com/browse/" + id,
	}
	// Second column reads "Album • Artist[ & Artist] • 1997"; the year and
	// even the artist can be missing.
	parts := strings.Split(runsText(cols[1]), " • ")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) > 0 {
		a.Kind = parts[0]
		parts = parts[1:]
	}
	if n := len(parts); n > 0 && isYear(parts[n-1]) {
		a.Year = parts[n-1]
		parts = parts[:n-1]
	}
	a.Artist = strings.Join(parts, ", ")
	return a, true
}

func runsText(col any) string {
	var b strings.Builder
	for _, r := range list(dig(col, "musicResponsiveListItemFlexColumnRenderer", "text", "runs")) {
		b.WriteString(str(dig(r, "text")))
	}
	return b.String()
}

func pickThumb(thumbs []any) string {
	best, bestW := "", 0
	largest, largestW := "", -1
	for _, t := range thumbs {
		u := str(dig(t, "url"))
		w, _ := dig(t, "width").(float64)
		if u == "" {
			continue
		}
		if int(w) > largestW {
			largest, largestW = u, int(w)
		}
		if int(w) >= thumbMinWidth && (best == "" || int(w) < bestW) {
			best, bestW = u, int(w)
		}
	}
	if best != "" {
		return best
	}
	return largest
}

func isYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// dig follows map keys from v and returns nil as soon as a step is missing or
// not a map.
func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}
