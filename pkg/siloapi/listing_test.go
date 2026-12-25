package siloapi

import (
	"context"
	"errors"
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

func TestListedInventory(t *testing.T) {
	c := listingServer(t,
		`{"content_id":"s1","type":"series","title":"A show","tvdb_id":"7"},{"content_id":"m1","type":"movie","title":"B movie"},{"content_id":"m9","type":"movie","title":"New"}`,
		// An episode can come before its series, and on another page.
		`{"content_id":"e1","type":"episode","series_id":"s1","season_number":2,"episode_number":1,"versions":[{"file_id":"10","library_id":"1","file_path":"/media/A/Season 02/e1.mkv"},{"file_id":"3","library_id":"2","file_path":"/other/e1.mkv"}]},
		{"content_id":"e2","type":"episode","series_id":"s1","season_number":0,"episode_number":4,"versions":[{"file_id":"9","library_id":"1","file_path":"/media/A/Specials/e4.mkv"}]},
		{"content_id":"e3","type":"episode","series_id":"hidden","season_number":1,"episode_number":1,"versions":[{"file_id":"11","library_id":"1","file_path":"/media/H/e.mkv"}]}`,
		`{"content_id":"m1","type":"movie","versions":[{"file_id":"5","library_id":"1","file_path":"/media/B/b.mkv"}]},
		{"content_id":"m2","type":"movie","title":"Hidden","versions":[{"file_id":"6","library_id":"1","file_path":"/media/C/c.mkv"}]},
		{"content_id":"s1","type":"series","title":"Stored title","versions":[]}`)
	var progress [][2]int
	inv, err := c.ListedInventory(context.Background(), listedLibrary, func(done, total int) { progress = append(progress, [2]int{done, total}) })
	if err != nil {
		t.Fatal(err)
	}
	want := newInventory(listedLibrary)
	want.Items = []Item{{ID: "s1", Type: "series", Title: "A show", TVDB: "7"}, {ID: "m1", Type: "movie", Title: "B movie"}, {ID: "m9", Type: "movie", Title: "New"}}
	want.Files = []Membership{
		{File: File{ID: "9", LibraryID: "1", Path: "/media/A/Specials/e4.mkv", ObservedRoot: "/media/A/Specials"}, ItemID: "s1", Kind: "series", Season: 0, Episode: 4},
		{File: File{ID: "10", LibraryID: "1", Path: "/media/A/Season 02/e1.mkv", ObservedRoot: "/media/A/Season 02"}, ItemID: "s1", Kind: "series", Season: 2, Episode: 1},
		{File: File{ID: "5", LibraryID: "1", Path: "/media/B/b.mkv", ObservedRoot: "/media/B"}, ItemID: "m1", Kind: "movie", Season: -1},
	}
	want.Seasons["s1"] = []Season{{Number: 0}, {Number: 2}}
	want.Listed = map[string]bool{"s1": true, "m1": true, "m9": true}
	if !reflect.DeepEqual(inv, want) {
		t.Fatalf("got  %+v\nwant %+v", inv, want)
	}
	if !reflect.DeepEqual(progress, [][2]int{{0, 3}, {2, 3}}) {
		t.Fatalf("progress %v", progress)
	}
}

func TestListedInventoryRefusesDoubtfulItems(t *testing.T) {
	c := listingServer(t,
		`{"content_id":"a","type":"movie"},{"content_id":"b","type":"movie"},{"content_id":"c","type":"movie"},{"content_id":"d","type":"series"},{"content_id":"e","type":"movie"},{"content_id":"f","type":"movie"}`,
		`{"content_id":"a","type":"movie","versions":[{"file_id":"1","library_id":"1","file_path":"/media/A/a.mkv"}]},
		{"content_id":"b","type":"movie","versions":[{"file_id":"1","library_id":"1","file_path":"/media/B/a.mkv"}]},
		{"content_id":"c","type":"series"},
		{"content_id":"d0","type":"episode","series_id":"d","season_number":1,"versions":[]},
		{"content_id":"e","type":"movie","versions":[{"file_id":"2","library_id":"1"}]},
		{"content_id":"f","type":"movie","versions":[{"file_id":"3","library_id":"1","file_path":"/media/F/f.mkv"}]}`)
	inv, err := c.ListedInventory(context.Background(), listedLibrary, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if inv.Refusals[id] == "" {
			t.Errorf("%s has no refusal", id)
		}
	}
	if inv.Refusals["f"] != "" || len(inv.Files) != 2 {
		t.Errorf("inventory %+v", inv)
	}
}

func TestListedInventoryFailures(t *testing.T) {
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
		c := listingServer(t, tc.catalog, tc.pages...)
		_, err := c.ListedInventory(context.Background(), listedLibrary, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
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

// Failing reads of single items end the library only when Silo fails otherwise
// too, or when there are very many.
func TestReadListedGivesUp(t *testing.T) {
	for name, tc := range map[string]struct {
		item, other int // what they answer
		reads       int
		down        bool
	}{
		"items refused":       {http.StatusForbidden, http.StatusOK, maxBroken, false},
		"items gone":          {http.StatusNotFound, http.StatusOK, maxBroken, false},
		"everything refused":  {http.StatusForbidden, http.StatusForbidden, maxUnreadInRow, true},
		"everything notfound": {http.StatusNotFound, http.StatusNotFound, maxUnreadInRow, true},
		"rate limit":          {http.StatusTooManyRequests, http.StatusOK, 1, true},
	} {
		probes := 0
		c := itemServer(t, 0, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/api/v2/libraries" {
				probes++
				w.WriteHeader(tc.other)
				fmt.Fprint(w, `{"items":[]}`)
				return true
			}
			w.WriteHeader(tc.item)
			return true
		})
		c.http = http.DefaultClient // without the wait between requests
		inv := newInventory(listedLibrary)
		read := c.ReadListed(context.Background(), &inv)
		reads := 0
		var err error
		for ; err == nil && reads < 2*maxBroken; reads++ {
			err = read(Item{ID: fmt.Sprint("m", reads)})
		}
		if err == nil || reads != tc.reads || probes != tc.reads/maxUnreadInRow || errors.Is(err, ErrSiloDown) != tc.down {
			t.Errorf("%s: %d reads, %d probes, %v", name, reads, probes, err)
		}
	}
}

// A full read keeps files in place when they are the same, and otherwise
// leaves the slice it found as it was.
func TestReplaceListedItem(t *testing.T) {
	file := func(item, id, root string) Membership {
		return Membership{File: File{ID: id, Path: "/media/" + id, ObservedRoot: root}, ItemID: item}
	}
	list := func() Inventory {
		inv := newInventory(listedLibrary)
		inv.Items = []Item{{ID: "a"}, {ID: "b"}}
		inv.Files = []Membership{file("a", "1", ""), file("b", "2", ""), file("a", "3", "")}
		inv.Listed = map[string]bool{"a": true, "b": true}
		inv.Refusals["a"] = "doubtful"
		return inv
	}
	full := newInventory(listedLibrary)
	full.Items = []Item{{ID: "a", Title: "Full"}}
	full.Files = []Membership{file("a", "1", "root"), file("a", "3", "root")}
	inv := list()
	before := inv.Files
	inv.replace("a", full)
	want := []Membership{file("a", "1", "root"), file("b", "2", ""), file("a", "3", "root")}
	if !reflect.DeepEqual(inv.Files, want) || &before[0] != &inv.Files[0] || inv.Items[0].Title != "Full" || inv.Listed["a"] || !inv.Listed["b"] || inv.Refusals["a"] != "" {
		t.Fatalf("same files: %+v", inv)
	}
	full.Files = []Membership{file("a", "3", "root"), file("a", "4", "root")}
	inv = list()
	before = inv.Files
	inv.replace("a", full)
	want = []Membership{file("b", "2", ""), file("a", "3", "root"), file("a", "4", "root")}
	if !reflect.DeepEqual(inv.Files, want) || !reflect.DeepEqual(before, list().Files) {
		t.Fatalf("other files: %+v, before %+v", inv.Files, before)
	}
	unread := newInventory(listedLibrary)
	unread.Unread = []Unread{{ID: "a"}}
	inv = list()
	inv.replace("a", unread)
	if len(inv.Items) != 1 || !reflect.DeepEqual(inv.Files, []Membership{file("b", "2", "")}) || len(inv.Unread) != 1 {
		t.Fatalf("unread: %+v", inv)
	}
}
