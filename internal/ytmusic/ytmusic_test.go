package ytmusic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func loadFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/search_albums.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseAlbumsFixture(t *testing.T) {
	var doc any
	if err := json.Unmarshal(loadFixture(t), &doc); err != nil {
		t.Fatal(err)
	}
	got := parseAlbums(doc)
	// The fixture holds 3 real albums plus an artist item (non-MPREb browse
	// id) and an album item with a malformed flex column; both are skipped.
	if len(got) != 3 {
		t.Fatalf("got %d albums, want 3: %+v", len(got), got)
	}
	first := got[0]
	want := Album{
		ID:     "MPREb_yXhSI4FCUo6",
		Title:  "OK Computer",
		Artist: "Radiohead",
		Year:   "1997",
		Kind:   "Album",
		URL:    "https://music.youtube.com/browse/MPREb_yXhSI4FCUo6",
	}
	thumb := first.Thumbnail
	first.Thumbnail = ""
	if first != want {
		t.Fatalf("first album = %+v, want %+v", first, want)
	}
	if !strings.HasPrefix(thumb, "https://") || !strings.Contains(thumb, "w120-h120") {
		t.Fatalf("thumbnail = %q, want the 120px cover", thumb)
	}
	if got[1].Artist != "Vitamin String Quartet" || got[2].Title != "Kid A" {
		t.Fatalf("unexpected order or content: %+v", got)
	}
}

func TestParseItemColumns(t *testing.T) {
	item := func(second string) map[string]any {
		return map[string]any{
			"navigationEndpoint": map[string]any{"browseEndpoint": map[string]any{"browseId": "MPREb_x"}},
			"flexColumns": []any{
				map[string]any{"musicResponsiveListItemFlexColumnRenderer": map[string]any{"text": map[string]any{"runs": []any{map[string]any{"text": "T"}}}}},
				map[string]any{"musicResponsiveListItemFlexColumnRenderer": map[string]any{"text": map[string]any{"runs": []any{map[string]any{"text": second}}}}},
			},
		}
	}
	cases := []struct {
		second, kind, artist, year string
	}{
		{"EP • A & B • 2020", "EP", "A & B", "2020"},
		{"Single • 2021", "Single", "", "2021"},
		{"Album • Some Band", "Album", "Some Band", ""},
		{"Album • X • Y • 1999", "Album", "X, Y", "1999"},
	}
	for _, c := range cases {
		a, ok := parseItem(item(c.second))
		if !ok || a.Kind != c.kind || a.Artist != c.artist || a.Year != c.year {
			t.Errorf("%q: got %+v ok=%v, want kind=%q artist=%q year=%q", c.second, a, ok, c.kind, c.artist, c.year)
		}
	}
	if _, ok := parseItem(map[string]any{"flexColumns": "nope"}); ok {
		t.Error("malformed item accepted")
	}
}

func TestParseAlbumsEmpty(t *testing.T) {
	got := parseAlbums(map[string]any{"contents": map[string]any{}})
	if got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want empty non-nil slice", got)
	}
}

func TestSearchAlbumsRequest(t *testing.T) {
	fixture := loadFixture(t)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()

	c := New()
	c.endpoint = srv.URL
	got, err := c.SearchAlbums(context.Background(), "ok computer")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d albums", len(got))
	}
	if body["query"] != "ok computer" || body["params"] != albumsFilter {
		t.Fatalf("request body = %v", body)
	}
	if dig(body, "context", "client", "clientName") != "WEB_REMIX" {
		t.Fatalf("client context = %v", body["context"])
	}
}

func TestSearchAlbumsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := New()
	c.endpoint = srv.URL
	if _, err := c.SearchAlbums(context.Background(), "x"); err == nil {
		t.Fatal("want error for 500")
	}
}
