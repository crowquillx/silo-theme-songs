package pluginapp

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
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
	mu      sync.Mutex
	asked   []string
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
	return p.fakeProvider.Select(ctx, t)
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
// the report, the files and the known items. It also returns the questions
// asked of the sources.
func (w *world) run(t *testing.T, mode string) (string, []string) {
	t.Helper()
	w.general.asked, w.anime.asked = nil, nil
	r := w.server.Execute(context.Background(), mode, nil)
	r.At = time.Time{}
	var files []string
	if err := filepath.WalkDir(w.silo.root, func(path string, _ fs.DirEntry, err error) error {
		files = append(files, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := readSchedule(w.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(saved.Known["lib"])
	out, err := json.MarshalIndent([]any{r, files, saved.Known}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(out), w.silo.root, "LIBRARY"), append(w.general.asked, w.anime.asked...)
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

// Runs read through Silo's listing must report and do exactly what runs that
// read every item do.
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
		"listing not found":  {page: func(*fakeSilo, int) int { return http.StatusNotFound }},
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
				}
			}
			listed.silo.failed, full.silo.failed = tc.failed, tc.failed
			for i, mode := range []string{"preview", "sync", "sync"} {
				if i == 2 && tc.change != nil {
					for _, w := range []*world{listed, full} {
						tc.change(&w.cfg)
						if err := w.server.ConfigureLocal(context.Background(), w.cfg); err != nil {
							t.Fatal(err)
						}
					}
				}
				got, asked := listed.run(t, mode)
				want, needed := full.run(t, mode)
				sameRuns(t, name+" run "+string(rune('1'+i)), got, want)
				// The listing can ask about an item that a full read refuses
				// or cannot read, but it asks nothing twice.
				for _, q := range needed {
					if !slices.Contains(asked, q) {
						t.Errorf("run %d did not ask about %s", i+1, q)
					}
				}
				slices.Sort(asked)
				if n := len(asked); len(slices.Compact(asked)) != n || n > len(needed)+3 {
					t.Errorf("run %d asked %d questions, a full run %d: %v", i+1, n, len(needed), asked)
				}
			}
		})
	}
}

// A run in which everything is settled reads no single item.
func TestSettledItemsAreNotRead(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	for _, title := range []string{"A", "B", "C", "D"} {
		silo.addMovie("movie:"+title, title)
	}
	p := &titledProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}, answers: map[string]error{"D": &provider.Error{Code: provider.Absent, Op: "themerrdb"}}}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	w := &world{silo: silo}
	// Each download reads its item before it starts and before publishing.
	if n := w.requests("/admin/items/", func() { s.Execute(context.Background(), "sync", nil) }); n != 6 {
		t.Fatalf("first run read items %d times", n)
	}
	var r Report
	if n := w.requests("/", func() { r = s.Execute(context.Background(), "sync", nil) }); n != 8 || len(r.Rows) != 4 {
		t.Fatalf("settled run made %d requests: %+v", n, r)
	}
	silo.addMovie("movie:E", "E")
	if n := w.requests("/admin/items/", func() { r = s.Execute(context.Background(), "sync", nil) }); n != 2 || r.Downloaded != 1 {
		t.Fatalf("run with a new movie read items %d times: %+v", n, r)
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
		silo := newFakeSilo(t, "movies")
		silo.addMovie("movie:1", "One")
		tc.limit(silo)
		s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
		if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		w := &world{silo: silo}
		var r Report
		if n := w.requests("/admin/catalog/items", func() { r = s.Execute(context.Background(), "sync", nil) }); n != tc.listed || r.Downloaded != 1 {
			t.Errorf("%s: %d listing requests, %+v", name, n, r)
		}
	}
}

// eventProvider runs event during the first download.
type eventProvider struct {
	fakeProvider
	event func()
}

func (p *eventProvider) Fetch(ctx context.Context, c Candidate) (*provider.StagedAudio, error) {
	if p.event != nil {
		p.event()
		p.event = nil
	}
	return p.fakeProvider.Fetch(ctx, c)
}

// eventRun runs a download of n movies during whose first download event
// happens. It returns the server for another run.
func eventRun(t *testing.T, listing bool, n int, event func(*fakeSilo)) (*Server, *fakeSilo, Report, schedule) {
	t.Helper()
	silo := newFakeSilo(t, "movies")
	silo.noListing = !listing
	for i := range n {
		id := string(rune('a' + i))
		silo.addMovie("movie:"+id, "Movie "+id)
	}
	p := &eventProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}}
	p.event = func() {
		silo.mu.Lock()
		defer silo.mu.Unlock()
		event(silo)
	}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(context.Background(), "sync", nil)
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	return s, silo, r, saved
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

// A long download gives the library time to change. What changes costs only
// the items it concerns, and the next run sees them as they are then.
func TestLibraryChangesDuringDownload(t *testing.T) {
	move := func(from, to string) func(*fakeSilo) {
		return func(f *fakeSilo) {
			a, b := f.item("movie:"+from), f.item("movie:"+to)
			a.videos[0].root = a.dir
			b.videos = append(b.videos, a.videos...)
			a.videos = nil
		}
	}
	for name, tc := range map[string]struct {
		event func(*fakeSilo)
		// listed and full are what runs with and without the listing do.
		listed, full string
		known        string
		next         string
	}{
		"item deleted": {
			event:  func(f *fakeSilo) { f.remove("movie:b") },
			listed: "a downloaded, b read_failed, c downloaded, d downloaded",
			full:   "a downloaded, b refused, c downloaded, d downloaded",
			known:  "a c d",
			next:   "a discovered, c discovered, d discovered",
		},
		// The new owner of a moved file waits for the next run: until then the
		// file counts as the other item's too.
		"file moved from the item being downloaded": {
			event:  move("a", "b"),
			listed: "a refused, b refused, c downloaded, d downloaded",
			full:   "a refused, b downloaded, c downloaded, d downloaded",
			known:  "a b c d",
			next:   "a refused, b downloaded, b downloaded, c discovered, d discovered",
		},
		"file moved between items not yet read": {
			event:  move("d", "c"),
			listed: "a downloaded, b downloaded, c refused, d refused",
			full:   "a downloaded, b downloaded, c downloaded, d refused",
			known:  "a b c d",
			next:   "a discovered, b discovered, c downloaded, c downloaded, d refused",
		},
		"item added": {
			event: func(f *fakeSilo) {
				f.add("movie:e", "movie", "Movie e", fakeVideo{id: "e", path: "Movie e/a.mkv", season: -1})
			},
			listed: "a downloaded, b downloaded, c downloaded, d downloaded",
			full:   "a downloaded, b downloaded, c downloaded, d downloaded",
			known:  "a b c d",
			next:   "a discovered, b discovered, c discovered, d discovered, e downloaded",
		},
		"item added to another's folder": {
			event: func(f *fakeSilo) {
				f.add("movie:e", "movie", "Movie e", fakeVideo{id: "e", path: "Movie c/b.mkv", season: -1, root: filepath.Join(f.root, "Movie c")})
			},
			listed: "a downloaded, b downloaded, c refused, d downloaded",
			full:   "a downloaded, b downloaded, c refused, d downloaded",
			known:  "a b c d",
			next:   "a discovered, b discovered, c refused, d discovered, e refused",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, full, _ := eventRun(t, false, 4, tc.event)
			if got := actions(full); got != tc.full {
				t.Errorf("without the listing: %s", got)
			}
			s, _, r, saved := eventRun(t, true, 4, tc.event)
			if got := actions(r); got != tc.listed {
				t.Errorf("with the listing: %s, errors %v", got, r.Errors)
			}
			slices.Sort(saved.Known["lib"])
			if got := strings.ReplaceAll(strings.Join(saved.Known["lib"], " "), "movie:", ""); got != tc.known || saved.LastFullRun.IsZero() {
				t.Errorf("known items %s, last full run %v", got, saved.LastFullRun)
			}
			if r.Partial != strings.Contains(tc.listed, "read_failed") {
				t.Errorf("partial %v, errors %v", r.Partial, r.Errors)
			}
			if got := actions(s.Execute(context.Background(), "sync", nil)); got != tc.next {
				t.Errorf("next run: %s", got)
			}
		})
	}
}

// When Silo stops answering or limits requests during a download, the run
// gives up on the library, says what it did and does not count as the day's.
func TestSiloFailsDuringDownload(t *testing.T) {
	for name, tc := range map[string]struct {
		status, unread int
		reason         string
	}{
		"rate limit": {http.StatusTooManyRequests, 0, "rate limit"},
		"down":       {http.StatusInternalServerError, 10, "10 item reads failed"},
		"refused":    {http.StatusForbidden, 10, "10 item reads failed"},
		"proxy":      {http.StatusNotFound, 10, "10 item reads failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, silo, r, saved := eventRun(t, true, 15, func(f *fakeSilo) {
				f.write("Movie o/theme.mp3")
				f.remove("movie:b")
				f.failed, f.failStatus = "/*", tc.status
			})
			unread, reason := 0, ""
			for _, row := range r.Rows {
				if row.Action == "read_failed" {
					unread++
				} else if row.Item == "Library" {
					reason = row.Reason
				}
			}
			if !strings.Contains(reason, tc.reason) || unread != tc.unread || r.Downloaded != 0 || len(r.Rows) != 2+unread ||
				!r.Partial || !strings.Contains(strings.Join(r.Errors, "\n"), "rest of its items were not checked") {
				t.Fatalf("report %+v", r)
			}
			if !saved.LastFullRun.IsZero() || saved.Known["lib"] != nil {
				t.Fatalf("recorded as a full run: %+v", saved)
			}
			if tc.status == http.StatusTooManyRequests {
				return // the client waits for the hour Silo asked for
			}
			silo.mu.Lock()
			silo.failed = ""
			silo.mu.Unlock()
			if r = s.Execute(context.Background(), "sync", nil); r.Downloaded != 13 || r.Partial {
				t.Fatalf("next run %+v", r)
			}
		})
	}
}

// Items that are settled are not read, so broken items far apart look like
// failures in a row. They cost only themselves while Silo answers otherwise.
func TestBrokenItemsApart(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	silo.broken = map[string]int{}
	for i := range 11 {
		id := string(rune('a' + i))
		silo.addMovie("broken:"+id, id+" broken")
		silo.broken["broken:"+id] = http.StatusInternalServerError
		silo.addMovie("movie:"+id, id+" movie")
		silo.write(id + " movie/theme.mp3")
	}
	silo.addMovie("movie:new", "new")
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(context.Background(), "sync", nil)
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if r.Downloaded != 1 || strings.Count(actions(r), "read_failed") != 11 || !r.Partial || saved.LastFullRun.IsZero() || len(saved.Known["lib"]) != 12 {
		t.Errorf("known %v, report %+v", saved, r)
	}
	// They are new to every later run, which must reach the other new items.
	silo.addMovie("movie:newer", "newer")
	silo.broken["broken:a"] = http.StatusForbidden
	r = s.Execute(context.Background(), "sync", map[string][]string{"lib": {"broken:a", "broken:b", "movie:newer"}})
	if got := actions(r); got != "broken:a read_failed, broken:b read_failed, newer downloaded" {
		t.Fatalf("run for new items: %s, errors %v", got, r.Errors)
	}
}

// A run that Silo's outage cut short is repeated within the hour, but not so
// that the repeats download more than the limit.
func TestRepeatedRunsKeepDownloadLimit(t *testing.T) {
	for limit, counted := range map[int]bool{0: false, 2: true} {
		silo := newFakeSilo(t, "movies")
		for i := range 15 {
			id := string(rune('a' + i))
			silo.addMovie("movie:"+id, "Movie "+id)
		}
		silo.served = func(path string) {
			if path == "/catalog/items/movie:b" {
				silo.failed = "/*"
			}
		}
		s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
		cfg.MaxDownloads = limit
		if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		r := s.Execute(context.Background(), "sync", nil)
		saved, err := readSchedule(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		if r.Downloaded != 1 || !strings.Contains(strings.Join(r.Errors, "\n"), "rest of its items were not checked") || saved.LastFullRun.IsZero() == counted {
			t.Errorf("limit %d: last full run %v, report %+v", limit, saved.LastFullRun, r)
		}
	}
}

func TestCancelledListedRun(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:1", "One")
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"/admin/catalog/items", "/catalog/items/movie:1"} {
		ctx, cancel := context.WithCancel(context.Background())
		silo.mu.Lock()
		silo.served = func(path string) {
			if path == at {
				cancel()
			}
		}
		silo.mu.Unlock()
		if r := s.Execute(ctx, "sync", nil); r.State != "cancelled" || r.Downloaded != 0 {
			t.Fatalf("cancelled at %s: %+v", at, r)
		}
		cancel()
	}
}
