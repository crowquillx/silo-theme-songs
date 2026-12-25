package siloapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// listingServer answers the listing with one JSON array of rows per page.
func listingServer(t *testing.T, catalog string, pages ...string) *Client {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Profile-Id") != "primary" {
			t.Errorf("%s sent without the profile", r.URL.Path)
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/v2/catalog":
			fmt.Fprintf(w, `{"items":[%s],"page":{"has_more":false}}`, catalog)
		case "/api/v2/admin/catalog/items":
			if q.Get("library_id") != "1" || q.Get("include_file_paths") != "true" || q.Get("limit") != "200" {
				t.Errorf("query %v", q)
			}
			n := 0
			fmt.Sscan(q.Get("cursor"), &n)
			if pages[n] == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			more := ""
			if n+1 < len(pages) {
				more = fmt.Sprintf(`,"next_cursor":"%d"`, n+1)
			}
			fmt.Fprintf(w, `{"items":[%s],"page":{"has_more":%t%s}}`, pages[n], more != "", more)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	t.Cleanup(s.Close)
	c, err := New(s.URL, "key", "primary")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var listedLibrary = Library{ID: "1", Type: "mixed", Paths: []string{"/media"}}

func listedFiles(c *Client) (Inventory, error) {
	items, err := c.Catalog(context.Background(), listedLibrary)
	if err != nil {
		return Inventory{}, err
	}
	return c.ListFiles(context.Background(), listedLibrary, items)
}

func TestListFiles(t *testing.T) {
	c := listingServer(t,
		`{"content_id":"s1","type":"series","title":"A show","tvdb_id":"7"},{"content_id":"m1","type":"movie","title":"B movie"},{"content_id":"m9","type":"movie","title":"New"}`,
		// An episode can come before its series, and on another page.
		`{"content_id":"e1","type":"episode","series_id":"s1","season_number":2,"episode_number":1,"versions":[{"file_id":"10","library_id":"1","file_path":"/media/A/Season 02/e1.mkv"},{"file_id":"3","library_id":"2","file_path":"/other/e1.mkv"}]},
		{"content_id":"e2","type":"episode","series_id":"s1","season_number":0,"episode_number":4,"versions":[{"file_id":"9","library_id":"1","file_path":"/media/A/Specials/e4.mkv"}]},
		{"content_id":"e3","type":"episode","series_id":"hidden","season_number":1,"episode_number":1,"versions":[{"file_id":"11","library_id":"1","file_path":"/media/H/e.mkv"}]}`,
		`{"content_id":"m1","type":"movie","versions":[{"file_id":"5","library_id":"1","file_path":"/media/B/b.mkv"}]},
		{"content_id":"m2","type":"movie","title":"Hidden","versions":[{"file_id":"6","library_id":"1","file_path":"/media/C/c.mkv"}]},
		{"content_id":"s1","type":"series","title":"Stored title","versions":[]}`)
	inv, err := listedFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	want := newInventory(listedLibrary)
	want.Items = []Item{{ID: "s1", Type: "series", Title: "A show", TVDB: "7"}, {ID: "m1", Type: "movie", Title: "B movie"}, {ID: "m9", Type: "movie", Title: "New"}}
	want.Files = []Membership{
		{File: File{ID: "10", LibraryID: "1", Path: "/media/A/Season 02/e1.mkv", ObservedRoot: "/media/A/Season 02"}, ItemID: "s1", Kind: "series", Season: 2, Episode: 1},
		{File: File{ID: "9", LibraryID: "1", Path: "/media/A/Specials/e4.mkv", ObservedRoot: "/media/A/Specials"}, ItemID: "s1", Kind: "series", Season: 0, Episode: 4},
		{File: File{ID: "5", LibraryID: "1", Path: "/media/B/b.mkv", ObservedRoot: "/media/B"}, ItemID: "m1", Kind: "movie", Season: -1},
	}
	want.Seasons["s1"] = []Season{{Number: 0}, {Number: 2}}
	want.Listed = map[string]bool{"s1": true, "m1": true, "m9": true}
	if !reflect.DeepEqual(inv, want) {
		t.Fatalf("got  %+v\nwant %+v", inv, want)
	}
}

func TestListFilesDoubtfulItems(t *testing.T) {
	c := listingServer(t,
		`{"content_id":"a","type":"movie"},{"content_id":"b","type":"movie"},{"content_id":"c","type":"movie"},{"content_id":"d","type":"series"},{"content_id":"e","type":"movie"},{"content_id":"f","type":"movie"}`,
		`{"content_id":"a","type":"movie","versions":[{"file_id":"1","library_id":"1","file_path":"/media/A/a.mkv"}]},
		{"content_id":"b","type":"movie","versions":[{"file_id":"1","library_id":"1","file_path":"/media/B/a.mkv"}]},
		{"content_id":"c","type":"series"},
		{"content_id":"d0","type":"episode","series_id":"d","season_number":1,"versions":[]},
		{"content_id":"e","type":"movie","versions":[{"file_id":"2","library_id":"1"}]},
		{"content_id":"f","type":"movie","versions":[{"file_id":"3","library_id":"1","file_path":"/media/F/f.mkv"}]}`)
	inv, err := listedFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range inv.Items {
		if digest := inv.Digest(item); (digest == "") != (item.ID != "f") {
			t.Errorf("%s has digest %q", item.ID, digest)
		}
	}
}

func TestListFilesFailures(t *testing.T) {
	movie := `{"content_id":"a","type":"movie"}`
	for name, tc := range map[string]struct {
		catalog string
		pages   []string
		want    string
	}{
		"page fails":        {movie, []string{movie, ""}, "HTTP 500"},
		"repeated item":     {movie, []string{movie, movie}, "out of order"},
		"duplicate catalog": {movie + "," + movie, []string{movie}, "duplicate"},
	} {
		_, err := listedFiles(listingServer(t, tc.catalog, tc.pages...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Everything a listing shows about an item counts, and nothing else does.
func TestDigest(t *testing.T) {
	build := func(change func(*Inventory)) string {
		inv := newInventory(listedLibrary)
		inv.Items = []Item{{ID: "a", Type: "series", Title: "A", Year: 2000, TMDB: "1", TVDB: "2", IMDB: "3"}}
		inv.Files = []Membership{
			{File: File{ID: "1", LibraryID: "1", Path: "/media/A/S1/e1.mkv", ObservedRoot: "/media/A"}, ItemID: "a", Kind: "series", Season: 1, Episode: 1},
			{File: File{ID: "2", LibraryID: "1", Path: "/media/A/S1/e2.mkv", ObservedRoot: "/media/A"}, ItemID: "a", Kind: "series", Season: 1, Episode: 2},
			{File: File{ID: "9", LibraryID: "1", Path: "/media/B/b.mkv", ObservedRoot: "/media/B"}, ItemID: "b", Kind: "movie", Season: -1},
		}
		if change != nil {
			change(&inv)
		}
		inv.Index()
		return inv.Digest(inv.Items[0])
	}
	base := build(nil)
	for name, change := range map[string]func(*Inventory){
		"order":         func(i *Inventory) { i.Files[0], i.Files[1] = i.Files[1], i.Files[0] },
		"season ID":     func(i *Inventory) { i.Files[0].SeasonID = "s" },
		"folder":        func(i *Inventory) { i.Files[0].ObservedRoot = "/media/A/S1" },
		"other item":    func(i *Inventory) { i.Files[2].ID = "10" },
		"themes":        func(i *Inventory) { i.Items[0].Themes = &Themes{} },
		"file versions": func(i *Inventory) { i.Items[0].Versions = []Version{{FileID: "1"}} },
	} {
		if got := build(change); got != base {
			t.Errorf("%s changes the digest", name)
		}
	}
	for name, change := range map[string]func(*Inventory){
		"title":         func(i *Inventory) { i.Items[0].Title = "B" },
		"year":          func(i *Inventory) { i.Items[0].Year++ },
		"tmdb":          func(i *Inventory) { i.Items[0].TMDB = "" },
		"tvdb":          func(i *Inventory) { i.Items[0].TVDB = "" },
		"imdb":          func(i *Inventory) { i.Items[0].IMDB = "" },
		"path":          func(i *Inventory) { i.Files[0].Path = "/media/A/S1/e9.mkv" },
		"file ID":       func(i *Inventory) { i.Files[0].ID = "7" },
		"season":        func(i *Inventory) { i.Files[0].Season = 2 },
		"episode":       func(i *Inventory) { i.Files[0].Episode = 3 },
		"file gone":     func(i *Inventory) { i.Files = i.Files[1:] },
		"library paths": func(i *Inventory) { i.Library.Paths = []string{"/media", "/more"} },
	} {
		if got := build(change); got == base || got == "" {
			t.Errorf("%s: digest %q", name, got)
		}
	}
	for name, change := range map[string]func(*Inventory){
		"refused":            func(i *Inventory) { i.Refusals["a"] = "x" },
		"no observed root":   func(i *Inventory) { i.Files[0].ObservedRoot = "" },
		"root elsewhere":     func(i *Inventory) { i.Files[0].ObservedRoot = "/media/B" },
		"root is library":    func(i *Inventory) { i.Files[0].ObservedRoot = "/media" },
		"outside of library": func(i *Inventory) { i.Files[0].Path, i.Files[0].ObservedRoot = "/x/A/e.mkv", "/x/A" },
	} {
		if got := build(change); got != "" {
			t.Errorf("%s: digest %q", name, got)
		}
	}
}

func TestCanList(t *testing.T) {
	const can, me = `{"item_file_paths":true}`, `{"id":"7"}`
	for name, tc := range map[string]struct {
		capability, me, user string // empty answers HTTP 404
		want                 string // the error, empty for none
	}{
		"no limit":         {can, me, `{"id":"7","max_playback_quality":null,"effective_policy":{"max_playback_quality":""}}`, ""},
		"account limit":    {can, me, `{"id":"7","max_playback_quality":null,"effective_policy":{"max_playback_quality":"1080p"}}`, "has a playback quality limit"},
		"older Silo":       {"", "", "", "HTTP 404"},
		"no file paths":    {`{"state":"available"}`, "", "", ErrNoListing.Error()},
		"no account":       {can, "", "", "HTTP 404"},
		"no account ID":    {can, `{}`, "", "does not show"},
		"no user":          {can, me, "", "HTTP 404"},
		"another user":     {can, me, `{"id":"8","effective_policy":{"max_playback_quality":""}}`, "does not show"},
		"no policy":        {can, me, `{"id":"7"}`, "does not show"},
		"no policy limits": {can, me, `{"id":"7","effective_policy":{}}`, "does not show"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := map[string]string{"/api/v2/admin/catalog/capabilities": tc.capability, "/api/v2/account/me": tc.me, "/api/v2/admin/users/7": tc.user}[r.URL.Path]
			if body == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, body)
		}))
		c, err := New(s.URL, "key", "primary")
		if err != nil {
			t.Fatal(err)
		}
		if err = c.CanList(context.Background()); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		s.Close()
	}
}
