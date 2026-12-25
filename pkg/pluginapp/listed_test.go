package pluginapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// titledProvider answers by item title and records what it was asked.
type titledProvider struct {
	fakeProvider
	answers map[string]error
	// gone lists the item IDs whose video YouTube no longer has.
	gone  map[string]bool
	mu    sync.Mutex
	asked []string
}

func (p *titledProvider) Fetch(ctx context.Context, c Candidate) (*provider.StagedAudio, error) {
	if p.gone[strings.TrimPrefix(c.ID, "fixture-")] {
		return nil, &provider.GoneError{Err: &provider.Error{Code: provider.UnavailableMedia, Op: "removed"}}
	}
	return p.fakeProvider.Fetch(ctx, c)
}

func (p *titledProvider) Select(ctx context.Context, t Target) ([]Candidate, error) {
	p.mu.Lock()
	question := t.Item.ID
	if t.Season != nil {
		question += " season"
		for _, e := range t.Episodes {
			question += " " + string(rune('0'+e))
		}
	}
	p.asked = append(p.asked, question)
	p.mu.Unlock()
	if err := p.answers[t.Item.Title]; err != nil {
		return nil, err
	}
	c, err := p.fakeProvider.Select(ctx, t)
	for i := range c {
		c[i].URL = "https://example.invalid/" + c[i].ID
	}
	return c, err
}

func (f *fakeSilo) write(paths ...string) {
	f.t.Helper()
	for _, path := range paths {
		path = filepath.Join(f.root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("file"), 0644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// add adds an item whose files are given relative to the library folder, and
// creates those that are not marked missing.
func (f *fakeSilo) add(id, kind, title string, videos ...fakeVideo) *fakeItem {
	f.t.Helper()
	item := &fakeItem{id: id, kind: kind, title: title, dir: filepath.Join(f.root, title), videos: videos}
	if kind == "series" {
		item.tvdb = "1"
	}
	f.owners[id] = item.dir
	for i := range item.videos {
		v := &item.videos[i]
		if !v.missing {
			f.write(v.path)
		}
		v.path = filepath.Join(f.root, v.path)
		if kind == "series" && filepath.Dir(v.path) != item.dir {
			rel, _ := filepath.Rel(item.dir, v.path)
			f.owners[id+":s"+string(rune('0'+v.season))] = filepath.Join(item.dir, strings.Split(rel, "/")[0])
		}
	}
	f.items = append(f.items, item)
	return item
}

// addEverything builds a library with every folder layout, file state and
// provider answer that changes a report.
func addEverything(f *fakeSilo) map[string]error {
	movie := func(id, path string) fakeVideo { return fakeVideo{id: id, path: path, season: -1} }
	f.add("m01", "movie", "Plain", movie("101", "Plain/a.mkv"))
	f.add("m02", "movie", "Absent", movie("102", "Absent/a.mkv"))
	f.add("m03", "movie", "No ID", movie("103", "No ID/a.mkv"))
	f.add("m04", "movie", "Source down", movie("104", "Source down/a.mkv"))
	f.add("m05", "movie", "Review", movie("105", "Review/a.mkv"))
	f.add("m06", "movie", "Root theme", movie("106", "Root theme/a.mkv"))
	f.write("Root theme/theme.mp3")
	f.add("m07", "movie", "User audio", movie("107", "User audio/a.mkv"))
	f.write("User audio/theme-music/mine.mp3")
	f.add("m08", "movie", "Nested", movie("108", "Nested/versions/a.mkv"))
	f.add("m09", "movie", "Loose", movie("109", "loose.mkv"))
	f.add("m10", "movie", "Unknown video", movie("110", "Unknown video/a.mkv"))
	f.write("Unknown video/trailer.mkv")
	f.add("m11", "movie", "Replaced file", movie("99", "Replaced file/a.mkv"), fakeVideo{id: "111", path: "Replaced file/old.mkv", season: -1, missing: true})
	f.add("m12", "movie", "Unmatched file", movie("112", "Unmatched file/a.mkv"), fakeVideo{id: "113", path: "Unmatched file/b.mkv", season: -1, missing: true})
	f.write("Unmatched file/b.mkv")
	f.add("m13", "movie", "Deleted", movie("114", "Deleted/a.mkv"))
	if err := os.Remove(filepath.Join(f.root, "Deleted/a.mkv")); err != nil {
		f.t.Fatal(err)
	}
	f.add("m14", "movie", "Two libraries", movie("115", "Two libraries/a.mkv"), fakeVideo{id: "116", path: "../elsewhere/a.mkv", season: -1, library: "music"})
	f.add("m15", "movie", "Other library", fakeVideo{id: "117", path: "../elsewhere/b.mkv", season: -1, library: "music"})
	f.add("m16", "movie", "Shared", movie("118", "Shared/a.mkv"))
	f.add("m17", "movie", "Shared too", movie("119", "Shared/b.mkv")).dir = filepath.Join(f.root, "Shared")
	f.add("m18", "movie", "Beside hidden", movie("120", "Beside hidden/a.mkv"))
	f.add("m19", "movie", "Hidden", movie("121", "Beside hidden/b.mkv")).hidden = true
	f.add("m20", "movie", "Symlink", movie("122", "Symlink/a.mkv"))
	if err := os.Symlink("/nonexistent", filepath.Join(f.root, "Symlink/b.mkv")); err != nil {
		f.t.Fatal(err)
	}
	f.add("m21", "movie", "Bad path", movie("123", "Bad path/a.mkv")).videos[0].path = "a.mkv"
	f.add("m22", "movie", "Two copies", movie("124", "Two copies/a.mkv"), fakeVideo{id: "1000", path: "Two copies 4K/a.mkv", season: -1, root: filepath.Join(f.root, "Two copies 4K")})
	f.add("m23", "movie", "Other root", fakeVideo{id: "125", path: "Other root/a.mkv", season: -1, root: "/elsewhere"})
	f.add("m24", "movie", "Not listed", movie("126", "Not listed/a.mkv")).unlisted = true
	f.add("m25", "movie", "Excluded", movie("127", "Excluded/a.mkv"))

	show := func(title string, season, episode int, id, path string) fakeVideo {
		return fakeVideo{id: id, path: title + "/" + path, season: season, episode: episode}
	}
	double := show("Show", 1, 1, "204", "Season 01/e1-e2.mkv")
	double.last = 2
	f.add("s01", "series", "Show", show("Show", 1, 3, "201", "Season 01/e3.mkv"), show("Show", 0, 1, "202", "Specials/e1.mkv"), show("Show", 2, 1, "203", "Season 02/e1.mkv"), double)
	f.add("s02", "series", "Anime", show("Anime", 1, 1, "211", "Season 01/e1/e1.mkv"), show("Anime", 1, 2, "212", "Season 01/e2/e2.mkv"), show("Anime", 2, 1, "99213", "Season 02/e1.mkv"))
	f.add("s03", "series", "Flat anime", show("Flat anime", 1, 1, "221", "e1.mkv"), show("Flat anime", 1, 2, "222", "e2.mkv"))
	f.add("s04", "series", "Wrong season", show("Wrong season", 2, 1, "231", "Season 01/e1.mkv"))
	f.add("s05", "series", "Unmatched episode", show("Unmatched episode", 1, 1, "241", "Season 01/e1.mkv"), fakeVideo{id: "242", path: "Unmatched episode/Season 01/x.mkv", missing: true})
	f.write("Unmatched episode/Season 01/x.mkv")
	f.add("s06", "series", "No files")
	f.add("s07", "series", "Mixed anime", show("Mixed anime", 1, 1, "261", "Season 01/e1.mkv"), show("Mixed anime", 2, 1, "262", "e2.mkv"))
	f.add("s08", "series", "Anime no theme", show("Anime no theme", 1, 1, "271", "Season 01/e1.mkv"))
	return map[string]error{
		"Absent":      &provider.Error{Code: provider.Absent, Op: "themerrdb"},
		"No ID":       &provider.Error{Code: provider.MissingID, Op: "tmdb"},
		"Source down": &provider.Error{Code: provider.Transient, Op: "themerrdb"},
		"Review":      &provider.ReviewRequired{Reason: "pick one", Candidates: []provider.ReviewCandidate{{ID: "abcdefghijk", Title: "One"}}},
	}
}

// world is a server with its own copy of the library.
type world struct {
	silo           *fakeSilo
	server         *Server
	cfg            Config
	general, anime *titledProvider
}

func newWorld(t *testing.T, listing bool, set func(*Config)) *world {
	w := &world{silo: newFakeSilo(t, "mixed")}
	w.silo.noListing = !listing
	w.silo.pageSize = 5
	answers := addEverything(w.silo)
	staged := stagedAudio(t)
	w.general = &titledProvider{fakeProvider: fakeProvider{staged: staged}, answers: answers}
	w.anime = &titledProvider{fakeProvider: fakeProvider{staged: staged, claims: map[string]bool{"s02": true, "s03": true, "s07": true, "s08": true}}, answers: answers}
	w.server, w.cfg = newTestServer(t, w.silo, w.general, animeTitled{w.anime})
	w.cfg.ExcludeItems = []string{"m25"}
	w.cfg.Policy = destinations.Policy{FlatFallback: true}
	if set != nil {
		set(&w.cfg)
	}
	if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
		t.Fatal(err)
	}
	return w
}

// animeTitled gives every claimed season a theme, except one series.
type animeTitled struct{ *titledProvider }

func (p animeTitled) Select(ctx context.Context, t Target) ([]Candidate, error) {
	c, err := p.titledProvider.Select(ctx, t)
	if t.Item.Title == "Anime no theme" {
		return nil, err
	}
	return c, err
}

// run returns everything a run leaves behind, without the library's location:
// the report, the files and the saved state. It also returns the questions
// asked of the sources.
func (w *world) run(t *testing.T, mode string) (string, []string) {
	t.Helper()
	w.general.asked, w.anime.asked = nil, nil
	r := w.server.Execute(context.Background(), mode, nil)
	r.At = time.Time{}
	slices.Sort(r.Errors) // skipping items checks the saved themes first
	var files []string
	if err := filepath.WalkDir(w.silo.root, func(path string, _ fs.DirEntry, err error) error {
		files = append(files, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	out, err := json.MarshalIndent([]any{r, files, w.state(t)}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	// Hashes depend on the location too, so number them.
	hashes := map[string]string{}
	out = savedHash.ReplaceAllFunc(out, func(hash []byte) []byte {
		if hashes[string(hash)] == "" {
			hashes[string(hash)] = fmt.Sprint("hash ", len(hashes))
		}
		return []byte(hashes[string(hash)])
	})
	return strings.ReplaceAll(string(out), w.silo.root, "LIBRARY"), append(w.general.asked, w.anime.asked...)
}

var (
	savedTime = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]*Z"`)
	savedHash = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
)

// state returns what the server saved, without times, the settings' hash and
// the items that need no full read.
func (w *world) state(t *testing.T) map[string]any {
	t.Helper()
	state := map[string]any{}
	for path, v := range w.stateFiles(t) {
		if filepath.Base(path) == "stamps.json" {
			continue // file times and inodes
		}
		if path == scheduleFile {
			delete(v.(map[string]any), "reads")
			delete(v.(map[string]any), "settings") // depends on the address
		}
		if path == deadLinksFile {
			for _, link := range v.(map[string]any)["links"].(map[string]any) {
				link.(map[string]any)["tried"] = "TIME"
			}
		}
		state[path] = v
	}
	data, err := json.Marshal(state)
	if err == nil {
		err = json.Unmarshal(savedTime.ReplaceAll(data, []byte(`"TIME"`)), &state)
	}
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (w *world) stateFiles(t *testing.T) map[string]any {
	t.Helper()
	files := map[string]any{}
	if err := filepath.WalkDir(w.cfg.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".json" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var v any
		rel, _ := filepath.Rel(w.cfg.StateDir, path)
		err = json.Unmarshal(data, &v)
		files[rel] = v
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// age makes the saved full reads older by a number of days.
func (w *world) age(t *testing.T, days int) {
	t.Helper()
	saved, ok := w.stateFiles(t)[scheduleFile].(map[string]any)
	if !ok {
		return
	}
	libs, _ := saved["reads"].(map[string]any)
	for _, items := range libs {
		for _, v := range items.(map[string]any) {
			read := v.(map[string]any)
			read["r"] = int64(read["r"].(float64)) - int64(days)*24*60*60
		}
	}
	data, err := json.Marshal(saved)
	if err == nil {
		err = os.WriteFile(filepath.Join(w.cfg.StateDir, scheduleFile), data, 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// requests counts the requests to paths with a prefix while do runs.
func (w *world) requests(prefix string, do func()) int {
	n := 0
	set := func(f func(string)) {
		w.silo.mu.Lock()
		w.silo.served = f
		w.silo.mu.Unlock()
	}
	set(func(path string) {
		if strings.HasPrefix(path, prefix) {
			n++
		}
	})
	do()
	set(nil)
	return n
}

func sameRuns(t *testing.T, name, listed, full string) {
	t.Helper()
	if listed == full {
		return
	}
	a, b := strings.Split(listed, "\n"), strings.Split(full, "\n")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			from := max(0, i-8)
			t.Errorf("%s: line %d differs\nlisted:\n%s\nfull:\n%s", name, i, strings.Join(a[from:min(i+8, len(a))], "\n"), strings.Join(b[from:min(i+8, len(b))], "\n"))
			return
		}
	}
	t.Errorf("%s: %d lines listed, %d full", name, len(a), len(b))
}

// Runs that skip unchanged items must report, write and save exactly what runs
// that read every item do.
func TestListedRunsMatchFullRuns(t *testing.T) {
	redownload := func(c *Config) { c.Redownload = ptr(true) }
	for name, tc := range map[string]struct {
		set func(*Config)
		// change alters the settings for the last run.
		change func(*Config)
		// page is called before each listing page.
		page func(*fakeSilo, int) int
		// failed is an item whose reads fail.
		failed string
	}{
		"defaults":           {},
		"download limit":     {set: func(c *Config) { c.MaxDownloads = 2 }},
		"dry run":            {set: func(c *Config) { c.DryRun = ptr(true) }},
		"without anime":      {set: func(c *Config) { c.AnimeThemes = ptr(false) }},
		"volume change":      {set: redownload, change: func(c *Config) { c.ThemeLoudness = "-20" }},
		"volume kept":        {change: func(c *Config) { c.ThemeLoudness = "-20" }},
		"unread item":        {failed: "/catalog/items/m01"},
		"unread episodes":    {failed: "/catalog/series/s02/seasons/1/episodes"},
		"unread files":       {failed: "/admin/items/m12/files"},
		"unread, shared":     {failed: "/catalog/items/m17/versions"},
		"listing refused":    {page: func(*fakeSilo, int) int { return http.StatusForbidden }},
		"listing fails late": {page: func(_ *fakeSilo, page int) int { return map[int]int{3: http.StatusInternalServerError}[page] }},
		"file moves while listing": {page: func(f *fakeSilo, page int) int {
			// m01's file is listed under m01 first and under m22 later.
			from, to := f.item("m01"), f.item("m22")
			if page == 0 && len(from.videos) == 0 {
				from.videos, to.videos = to.videos[2:], to.videos[:2:2]
			}
			if page == 1 {
				to.videos = append(to.videos, from.videos...)
				from.videos = nil
			}
			return 0
		}},
		"item leaves while listing": {page: func(f *fakeSilo, page int) int {
			f.item("s02").unlisted = page > 0
			return 0
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			listed, full := newWorld(t, true, tc.set), newWorld(t, false, tc.set)
			if tc.page != nil {
				listed.silo.beforePage = func(page int) int { return tc.page(listed.silo, page) }
				for page := range 2 { // full reads see only the outcome
					tc.page(full.silo, page)
					tc.page(listed.silo, page)
				}
			}
			listed.silo.failed, full.silo.failed = tc.failed, tc.failed
			for i, mode := range []string{"preview", "sync", "sync", "preview", "sync"} {
				if i == 4 && tc.change != nil {
					for _, w := range []*world{listed, full} {
						tc.change(&w.cfg)
						if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
							t.Fatal(err)
						}
					}
				}
				got, asked := listed.run(t, mode)
				want, needed := full.run(t, mode)
				sameRuns(t, fmt.Sprintf("%s run %d", name, i+1), got, want)
				slices.Sort(asked)
				slices.Sort(needed)
				if asked, needed = slices.Compact(asked), slices.Compact(needed); !slices.Equal(asked, needed) {
					t.Errorf("run %d asked %v, a full run %v", i+1, asked, needed)
				}
			}
		})
	}
}

// settledWorld is a server for movies that have a theme or have none.
func settledWorld(t *testing.T, listing bool, movies int) *world {
	t.Helper()
	silo := newFakeSilo(t, "movies")
	silo.noListing = !listing
	silo.broken = map[string]int{}
	for i := range movies {
		silo.addMovie(fmt.Sprintf("movie:%03d", i), fmt.Sprintf("Movie %03d", i))
	}
	w := &world{silo: silo, general: &titledProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}, answers: map[string]error{"Movie 001": &provider.Error{Code: provider.Absent, Op: "themerrdb"}}}, anime: &titledProvider{}}
	w.server, w.cfg = newTestServer(t, silo, w.general, nil)
	if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) sync() Report { return w.server.Execute(context.Background(), "sync", nil) }

func TestUnchangedItemsAreNotRead(t *testing.T) {
	w := settledWorld(t, true, 4)
	reads := func(prefix string) (r Report, n int) {
		n = w.requests(prefix, func() { r = w.sync() })
		return r, n
	}
	// Without a clean read to go by, a run does not ask for the listing.
	if r, n := reads("/admin/catalog/"); n != 0 || r.Downloaded != 3 {
		t.Fatalf("first run made %d listing requests: %+v", n, r)
	}
	if r, n := reads("/"); n != 8 || len(r.Rows) != 4 {
		t.Fatalf("settled run made %d requests: %+v", n, r)
	}
	w.silo.addMovie("movie:new", "New")
	// One read finds the new movie, one is just before publishing.
	if r, n := reads("/admin/items/"); n != 2 || r.Downloaded != 1 {
		t.Fatalf("run with a new movie read items %d times: %+v", n, r)
	}
	// A run started from the page reads everything.
	if n := w.requests("/admin/items/", func() { <-w.server.start("sync", nil, true).done }); n != 5 {
		t.Fatalf("run from the page read items %d times", n)
	}
	w.cfg.MaxDownloads = 7
	if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
		t.Fatal(err)
	}
	if _, n := reads("/admin/items/"); n != 5 {
		t.Fatalf("run with other settings read items %d times", n)
	}
	if _, n := reads("/admin/items/"); n != 0 {
		t.Fatalf("run after it read items %d times", n)
	}
}

// Each item is read in full once in 30 days, about as many each day.
func TestItemsAreReadMonthly(t *testing.T) {
	const items, days = 3000, 90
	start := time.Now()
	perDay := map[int]int{}
	for i := range items {
		id := fmt.Sprint("item ", i)
		c := clean{Read: start.Unix()}
		var reads []int
		for day := range days + 1 {
			if now := start.Add(time.Duration(day) * 24 * time.Hour); c.due(id, now) {
				c.Read = now.Unix()
				perDay[day]++
				reads = append(reads, day)
			}
		}
		if len(reads) != days/30 || reads[1]-reads[0] != 30 {
			t.Fatalf("%s read on days %v", id, reads)
		}
	}
	for day := 1; day <= days; day++ {
		if n := perDay[day]; n < items/30*6/10 || n > items/30*14/10 {
			t.Errorf("%d of %d items due on day %d", n, items, day)
		}
	}
	w := settledWorld(t, true, 10)
	w.sync()
	for days, want := range map[int]int{0: 0, 30: 10} {
		w.age(t, days)
		if n := w.requests("/admin/items/", func() { w.sync() }); n != want {
			t.Errorf("%d of 10 items read after %d days", n, days)
		}
	}
}

// Silo's listing does not show an item's observed root, nor files that the
// item lost. A full read finds both, at the latest after 30 days.
func TestChangesNotListed(t *testing.T) {
	w := settledWorld(t, true, 3)
	w.sync()
	w.silo.item("movie:002").videos[0].root = "/elsewhere"
	if got := actions(w.sync()); got != "000 discovered, 001 source_unavailable, 002 discovered" {
		t.Fatalf("next run: %s", got)
	}
	// Once the item needs a theme, it is read first.
	files, err := filepath.Glob(filepath.Join(w.silo.root, "Movie 002", "theme-music", "*"))
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if got := actions(w.sync()); !strings.Contains(got, "002 refused") || strings.Contains(got, "downloaded") {
		t.Fatalf("run without the theme: %s", got)
	}
	// A refused item is read by every run.
	if n := w.requests("/admin/items/movie:002/", func() { w.sync() }); n != 1 {
		t.Fatalf("refused item read %d times", n)
	}
	w.silo.item("movie:000").videos[0].root = "/elsewhere"
	w.age(t, 30)
	if got := actions(w.sync()); !strings.Contains(got, "000 refused") {
		t.Fatalf("run a month later: %s", got)
	}
}

// A listing that ends early says nothing about the items it lacks, so those
// are read. Two items in one folder are refused whichever of them it lacks.
func TestListingEndsEarly(t *testing.T) {
	for _, settled := range []string{"", "a", "b"} {
		var got [2]string
		for i, listing := range []bool{true, false} {
			w := settledWorld(t, listing, 3)
			w.silo.pageSize, w.silo.lastPage = 1, 4 // the last item is missing
			add := func(id string) {
				w.silo.add("shared:"+id, "movie", "Shared "+id, fakeVideo{id: id, path: "Shared/" + id + ".mkv", season: -1, root: filepath.Join(w.silo.root, "Shared")})
			}
			if settled != "" {
				add(settled)
			}
			w.sync()
			for _, id := range []string{"a", "b"} {
				if id != settled {
					add(id)
				}
			}
			got[i], _ = w.run(t, "sync")
		}
		sameRuns(t, "settled "+settled, got[0], got[1])
		if n := strings.Count(got[0], "owner directory contains another catalog item"); n < 2 {
			t.Errorf("settled %q: %d refusals", settled, n)
		}
	}
}

// An item whose link is dead is tried when it is due, as when it is read in
// every run.
func TestDeadLinkOfUnchangedItem(t *testing.T) {
	var got [2][]string
	for i, listing := range []bool{true, false} {
		w := settledWorld(t, listing, 3)
		w.general.gone = map[string]bool{"movie:002": true}
		for range 3 {
			out, _ := w.run(t, "sync")
			got[i] = append(got[i], out)
		}
		w.general.gone = nil
		path := filepath.Join(w.cfg.StateDir, deadLinksFile)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var saved savedDeadLinks
		if err := json.Unmarshal(data, &saved); err != nil || len(saved.Links) != 1 {
			t.Fatal(string(data), err)
		}
		for key, link := range saved.Links {
			link.Tried -= 2 * 24 * 60 * 60
			saved.Links[key] = link
		}
		if data, err = json.Marshal(saved); err == nil {
			err = os.WriteFile(path, data, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		out, _ := w.run(t, "sync")
		got[i] = append(got[i], out)
	}
	for i := range got[0] {
		sameRuns(t, fmt.Sprint("run ", i+1), got[0][i], got[1][i])
		if want := map[bool]string{true: "download_failed", false: "downloaded"}[i < 3]; !strings.Contains(got[0][i], `"action": "`+want) {
			t.Errorf("run %d is not %s", i+1, want)
		}
	}
}

// An item refused for something that the listing does not show is refused
// again by the next run, also when it has a theme.
func TestRefusedItemStaysRefused(t *testing.T) {
	w := settledWorld(t, true, 2)
	group := filepath.Join(w.silo.root, "Group")
	w.silo.add("movie:deep", "movie", "Deep", fakeVideo{id: "deep", path: "Group/Deep/movie.mkv", season: -1, root: group})
	w.silo.write("Group/Deep/theme.mp3")
	w.cfg.Policy.Overrides = map[string]string{"lib/movie:deep/-1/" + group: filepath.Join(group, "Deep")}
	if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := actions(w.sync()); !strings.Contains(got, "deep refused") {
			t.Fatal(got)
		}
	}
}

// A file that Silo lost and that is back on disk refuses its item, as after a
// full read.
func TestLostFileReturns(t *testing.T) {
	w := settledWorld(t, true, 2)
	item := w.silo.item("movie:000")
	path := filepath.Join(w.silo.root, "Elsewhere", "old.mkv")
	item.videos = append(item.videos, fakeVideo{id: "old", path: path, season: -1, missing: true})
	w.sync()
	if n := w.requests("/admin/items/", func() { w.sync() }); n != 0 {
		t.Fatalf("read items %d times", n)
	}
	w.silo.write("Elsewhere/old.mkv")
	if got := actions(w.sync()); got != "000 refused, 001 source_unavailable" {
		t.Fatal(got)
	}
}

// Failed reads end a library after ten items in a row. Items between them
// count as when every item is read, whether they are settled or not.
func TestBrokenItems(t *testing.T) {
	for name, tc := range map[string]struct {
		broken func(i int) bool
		ends   bool
	}{
		"apart":         {func(i int) bool { return i%2 == 0 }, false},
		"nine in a row": {func(i int) bool { return i >= 5 && i < 14 }, false},
		"ten in a row":  {func(i int) bool { return i >= 5 && i < 15 }, true},
	} {
		for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound, http.StatusForbidden} {
			var got [2]string
			for i, listing := range []bool{true, false} {
				w := settledWorld(t, listing, 0)
				for i := range 24 {
					if !tc.broken(i) {
						w.silo.addMovie(fmt.Sprintf("movie:%03d", i), fmt.Sprintf("Movie %03d", i))
						w.silo.write(fmt.Sprintf("Movie %03d/theme.mp3", i))
					}
				}
				w.sync()
				w.silo.items = nil
				for i := range 24 {
					id := fmt.Sprintf("movie:%03d", i)
					w.silo.addMovie(id, fmt.Sprintf("Movie %03d", i))
					if tc.broken(i) {
						w.silo.broken[id] = status
					}
				}
				w.silo.addMovie("movie:new", "New")
				got[i], _ = w.run(t, "sync")
			}
			sameRuns(t, fmt.Sprint(name, " ", status), got[0], got[1])
			// Silo refusing an item altogether is main's business too; only a
			// passing failure is skipped.
			if status == http.StatusInternalServerError && strings.Contains(got[0], `"action": "downloaded"`) == tc.ends {
				t.Errorf("%s: %s", name, got[0])
			}
		}
	}
}

// A profile or account that may not play every file sees fewer files than the
// listing has.
func TestQualityLimitReadsEveryItem(t *testing.T) {
	for name, tc := range map[string]struct {
		limit  func(*fakeSilo)
		listed int
	}{
		"no limit":       {func(*fakeSilo) {}, 1},
		"profile":        {func(f *fakeSilo) { f.profile = map[string]any{"max_playback_quality": "1080p"} }, 0},
		"account":        {func(f *fakeSilo) { f.accountQuality = "1080p" }, 0},
		"account hidden": {func(f *fakeSilo) { f.failed, f.failStatus = "/admin/users/*", http.StatusForbidden }, 0},
	} {
		w := settledWorld(t, true, 1)
		w.sync()
		tc.limit(w.silo)
		var r Report
		n := w.requests("/admin/catalog/items", func() { r = w.sync() })
		if n != tc.listed || len(r.Rows) != 1 || r.Rows[0].Action != "discovered" {
			t.Errorf("%s: %d listing requests, %+v", name, n, r)
		}
	}
}

// eventProvider runs event during the first download.
type eventProvider struct {
	Provider
	event func()
}

func (p *eventProvider) Fetch(ctx context.Context, c Candidate) (*provider.StagedAudio, error) {
	if p.event != nil {
		p.event()
		p.event = nil
	}
	return p.Provider.Fetch(ctx, c)
}

// actions lists what a run did, by item.
func actions(r Report) string {
	var out []string
	for _, row := range r.Rows {
		out = append(out, strings.TrimPrefix(row.ItemID, "movie:")+" "+row.Action)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// A long download gives the library time to change. The rest of the run must
// do what it does when every item is read.
func TestLibraryChangesDuringDownload(t *testing.T) {
	move := func(from, to string) func(*fakeSilo) {
		return func(f *fakeSilo) {
			a, b := f.item("movie:"+from), f.item("movie:"+to)
			a.videos[0].root = a.dir
			b.videos = append(b.videos, a.videos...)
			a.videos = nil
		}
	}
	for name, event := range map[string]func(*fakeSilo){
		"item deleted":                     func(f *fakeSilo) { f.remove("movie:c") },
		"settled item deleted":             func(f *fakeSilo) { f.remove("movie:000") },
		"file moved from the item":         move("b", "c"),
		"file moved between new items":     move("d", "c"),
		"file moved from a settled item":   move("000", "c"),
		"file moved to a settled item":     move("c", "000"),
		"file moved between settled items": move("000", "002"),
		"item added": func(f *fakeSilo) {
			f.add("movie:e", "movie", "Movie e", fakeVideo{id: "e", path: "Movie e/a.mkv", season: -1})
		},
		"item added to another's folder": func(f *fakeSilo) {
			f.add("movie:e", "movie", "Movie e", fakeVideo{id: "e", path: "Movie c/b.mkv", season: -1, root: filepath.Join(f.root, "Movie c")})
		},
		"Silo down":       func(f *fakeSilo) { f.failed = "/*" },
		"Silo rate limit": func(f *fakeSilo) { f.failed, f.failStatus = "/*", http.StatusTooManyRequests },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var runs [2][2]string
			for i, listing := range []bool{true, false} {
				w := settledWorld(t, listing, 3)
				p := &eventProvider{Provider: w.general}
				w.server, w.cfg = newTestServer(t, w.silo, p, nil)
				if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
					t.Fatal(err)
				}
				w.sync()
				for _, id := range []string{"b", "c", "d"} {
					w.silo.addMovie("movie:"+id, "Movie "+id)
				}
				p.event = func() {
					w.silo.mu.Lock()
					defer w.silo.mu.Unlock()
					event(w.silo)
				}
				runs[i][0], _ = w.run(t, "sync")
				if p.event != nil {
					t.Fatal("nothing downloaded")
				}
				if w.silo.failStatus == http.StatusTooManyRequests {
					continue // the client waits for the hour Silo asked for
				}
				w.silo.mu.Lock()
				w.silo.failed = ""
				w.silo.mu.Unlock()
				runs[i][1], _ = w.run(t, "sync")
			}
			sameRuns(t, name, runs[0][0], runs[1][0])
			sameRuns(t, name+", next run", runs[0][1], runs[1][1])
		})
	}
}

func TestCancelledListedRun(t *testing.T) {
	w := settledWorld(t, true, 2)
	w.sync()
	w.silo.addMovie("movie:new", "New")
	for _, at := range []string{"/admin/catalog/items", "/catalog/items/movie:new"} {
		ctx, cancel := context.WithCancel(context.Background())
		w.silo.mu.Lock()
		w.silo.served = func(path string) {
			if path == at {
				cancel()
			}
		}
		w.silo.mu.Unlock()
		if r := w.server.Execute(ctx, "sync", nil); r.State != "cancelled" || r.Downloaded != 0 {
			t.Fatalf("cancelled at %s: %+v", at, r)
		}
		cancel()
	}
}
