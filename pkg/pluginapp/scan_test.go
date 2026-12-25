package pluginapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// folderChanges are the changes that make a series folder unsafe to write to,
// and what a run then says about each season.
var folderChanges = map[string]struct {
	change         func(show string) error
	action, reason string
}{
	"unknown video": {func(show string) error { return os.WriteFile(filepath.Join(show, "Season 02", "new.mkv"), nil, 0644) },
		"refused", "unknown video beneath media owner"},
	"catalog file gone": {func(show string) error { return os.Remove(filepath.Join(show, "Season 02", "e1.mkv")) },
		"refused", "missing or offline catalog file"},
	"symlink": {func(show string) error { return os.Symlink(show, filepath.Join(show, "link")) },
		"deferred", "symlink found beneath media owner: link; Silo does not list it yet, so the next run tries again"},
	"ignore file": {func(show string) error { return os.WriteFile(filepath.Join(show, ".nomedia"), nil, 0644) },
		"refused", "media owner is excluded by Silo's ignore files"},
}

func rowsWith(r Report, season int, action, reason string) int {
	n := 0
	for _, row := range r.Rows {
		if row.Season == season && row.Action == action && row.Reason == reason {
			n++
		}
	}
	return n
}

// The seasons of a series share one read of its folders. A change after that
// read is found before a download starts, and one during the download before
// publishing. Neither writes anything.
func TestFolderChangedAfterScanIsNotPublished(t *testing.T) {
	for name, tc := range folderChanges {
		// The season whose Select or Fetch the folder changes in. Season 1
		// needs nothing when season 2 is the one, so only the scan is shared.
		for _, when := range []string{"select 1", "select 2", "download"} {
			t.Run(name+" "+when, func(t *testing.T) {
				ctx := context.Background()
				silo := newFakeSilo(t, "series")
				show := silo.addSeries("series:1", "Show", "100")
				silo.addSeason(show, 2)
				anime := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t)}
				changed := false
				once := func() {
					if !changed {
						changed = true
						if err := tc.change(show.dir); err != nil {
							t.Error(err)
						}
					}
				}
				seasons, downloads := []int{1, 2}, int32(0)
				switch when {
				case "download":
					anime.onFetch = once
					seasons, downloads = []int{2}, 1
				default:
					if when == "select 2" {
						if err := os.WriteFile(filepath.Join(show.dir, "Season 01", "theme.mp3"), []byte("mine"), 0644); err != nil {
							t.Fatal(err)
						}
						seasons = []int{2}
					}
					anime.onSelect = func(target Target) {
						if target.Season != nil && strings.HasSuffix(when, fmt.Sprint(target.Season.Number)) {
							once()
						}
					}
				}
				s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
				if err := s.ConfigureLocal(ctx, cfg); err != nil {
					t.Fatal(err)
				}
				r := s.Execute(ctx, "sync", nil)
				if !changed || r.Downloaded != 0 || anime.calls.Load() != downloads {
					t.Fatalf("%d downloads started, %d published: %+v", anime.calls.Load(), r.Downloaded, r.Rows)
				}
				for _, season := range seasons {
					if rowsWith(r, season, tc.action, tc.reason) != 1 {
						t.Fatalf("season %d is not %s once with %q: %+v", season, tc.action, tc.reason, r.Rows)
					}
				}
				if when == "download" && !hasAction(r.Rows, "refused") {
					t.Fatalf("not refused before publishing: %+v", r.Rows)
				}
				for _, season := range []string{"Season 01", "Season 02"} {
					if entries, _ := os.ReadDir(filepath.Join(show.dir, season, "theme-music")); len(entries) != 0 {
						t.Fatalf("wrote to a changed folder: %v", entries)
					}
				}
			})
		}
	}
}

// A season with nothing to do can still be reported from the shared scan
// after a change, which the next run reports. Nothing is written or removed.
func TestFolderChangedAfterScanWithNothingToDo(t *testing.T) {
	for name, tc := range folderChanges {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			silo := newFakeSilo(t, "series")
			show := silo.addSeries("series:1", "Show", "100")
			season := silo.addSeason(show, 2)
			anime := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t)}
			s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if r := s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
				t.Fatalf("first run: %+v", r)
			}
			before := [][]string{themeFiles(t, season), themeFiles(t, filepath.Join(show.dir, "Season 01"))}
			changed := false
			anime.onSelect = func(target Target) {
				if target.Season != nil && !changed {
					changed = true
					if err := tc.change(show.dir); err != nil {
						t.Error(err)
					}
				}
			}
			r := s.Execute(ctx, "sync", nil)
			if !changed || rowsWith(r, 2, "discovered", "") != 1 {
				t.Fatalf("season 2 not reported from the scan: %+v", r.Rows)
			}
			if next := s.Execute(ctx, "sync", nil); rowsWith(next, 2, tc.action, tc.reason) != 1 {
				t.Fatalf("next run: %+v", next.Rows)
			}
			after := [][]string{themeFiles(t, season), themeFiles(t, filepath.Join(show.dir, "Season 01"))}
			if anime.calls.Load() != 2 || !reflect.DeepEqual(before, after) {
				t.Fatalf("%d downloads, themes %v, were %v", anime.calls.Load(), after, before)
			}
		})
	}
}

// A theme the user adds after the scan is seen before a download starts.
func TestThemeAddedAfterScanIsPreserved(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	show := silo.addSeries("series:1", "Show", "100")
	season := silo.addSeason(show, 2)
	anime := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t)}
	anime.onSelect = func(target Target) {
		if target.Season != nil && target.Season.Number == 2 {
			if err := os.WriteFile(filepath.Join(season, "theme.mp3"), []byte("mine"), 0644); err != nil {
				t.Error(err)
			}
		}
	}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(ctx, "sync", nil)
	if r.Downloaded != 1 || anime.calls.Load() != 1 || !hasAction(r.Rows, "preserved") {
		t.Fatalf("%d downloads, %+v", anime.calls.Load(), r)
	}
}

// A symlink that appears while a series is handled is read again from Silo,
// and the seasons after it do not reuse what was read before it.
func TestUnknownSymlinkInSeriesDefersEverySeason(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	show := silo.addSeries("series:1", "Show", "100")
	silo.addSeason(show, 2)
	link := filepath.Join(show.dir, "stray")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	anime := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t)}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(ctx, "sync", nil)
	deferred := 0
	for _, row := range r.Rows {
		if row.Action == "deferred" && strings.Contains(row.Reason, "stray") {
			deferred++
		}
	}
	if deferred != 2 || anime.calls.Load() != 0 {
		t.Fatalf("%d deferred, %d downloads: %+v", deferred, anime.calls.Load(), r)
	}
	// Once the symlink is gone both seasons get their themes.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if r = s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
		t.Fatalf("after removing the symlink: %+v", r)
	}
}

// Removing a theme needs the same fresh proof as publishing one: the scan the
// seasons share can be older than a change to the folder.
func TestFolderChangedAfterScanKeepsThemes(t *testing.T) {
	for _, change := range []bool{false, true} {
		ctx := context.Background()
		silo := newFakeSilo(t, "series")
		silo.noListing = true // or the second run notices before it scans
		show := silo.addSeries("series:1", "Show", "100")
		season := silo.addSeason(show, 2)
		both := []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}
		anime := &fakeProvider{claims: map[string]bool{"series:1": true}, candidates: both, staged: stagedAudio(t)}
		s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
		cfg.Redownload = ptr(true)
		if err := s.ConfigureLocal(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if r := s.Execute(ctx, "sync", nil); r.Downloaded != 4 {
			t.Fatalf("first run: %+v", r)
		}
		// Season 1 is scanned and keeps both. Season 2 then selects one.
		anime.onSelect = func(target Target) {
			if target.Season == nil || target.Season.Number != 2 {
				return
			}
			anime.candidates = both[:1]
			if change {
				if err := os.WriteFile(filepath.Join(show.dir, "new.mkv"), nil, 0644); err != nil {
					t.Error(err)
				}
			}
		}
		r := s.Execute(ctx, "sync", nil)
		files := themeFiles(t, season)
		if !change {
			if len(files) != 1 || !hasAction(r.Rows, "removed") {
				t.Fatalf("not removed from an unchanged folder: %v %+v", files, r.Rows)
			}
			continue
		}
		refused := false
		for _, row := range r.Rows {
			refused = refused || row.Action == "refused" && row.Season == 2 && strings.Contains(row.Reason, "unknown video beneath media owner")
		}
		if len(files) != 2 || hasAction(r.Rows, "removed") || !refused {
			t.Fatalf("removed from a changed folder: %v %+v", files, r.Rows)
		}
	}
}

// An episode symlink that appears after the library was read is read again
// from Silo, and removal is proved with that newer file list.
func TestRemovalUsesFilesReadAgain(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	show := silo.addSeries("series:1", "Show", "100")
	season := filepath.Join(show.dir, "Season 01")
	both := []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}
	anime := &fakeProvider{claims: map[string]bool{"series:1": true}, candidates: both, staged: stagedAudio(t)}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	cfg.Redownload = ptr(true)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
		t.Fatalf("first run: %+v", r)
	}
	target, link := filepath.Join(t.TempDir(), "e2.mkv"), filepath.Join(season, "e2.mkv")
	if err := os.WriteFile(target, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	reads := 0
	silo.served = func(path string) {
		// The last request of reading the item.
		if path != "/catalog/series/series:1/seasons/1/episodes" {
			return
		}
		if reads++; reads == 1 {
			if err := os.Symlink(target, link); err != nil {
				t.Error(err)
			}
			show.videos = append(show.videos, fakeVideo{id: "series:1-e2", path: link, season: 1, episode: 2})
		}
	}
	anime.candidates = both[:1]
	r := s.Execute(ctx, "sync", nil)
	if files := themeFiles(t, season); reads < 2 || len(files) != 1 || !hasAction(r.Rows, "removed") {
		t.Fatalf("%d reads, %v: %+v", reads, files, r)
	}
}

// changingProvider runs onConfirm while a link is confirmed.
type changingProvider struct {
	lookupProvider
	onConfirm func()
}

func (p *changingProvider) Confirm(ctx context.Context, t Target, c Candidate) (Candidate, error) {
	p.onConfirm()
	return p.lookupProvider.Confirm(ctx, t, c)
}

// A theme or unknown video that comes after the scan is seen before the link
// is confirmed, and a theme added while a link is replaced before the download.
func TestThemeAddedAroundConfirmIsPreserved(t *testing.T) {
	for _, when := range []string{"select", "video", "confirm"} {
		ctx := context.Background()
		silo := newFakeSilo(t, "movies")
		dir := silo.addMovie("1", "Movie").dir
		file, action := "theme.mp3", "preserved"
		if when == "video" {
			file, action = "new.mkv", "refused"
		}
		add := func() {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("mine"), 0644); err != nil {
				t.Error(err)
			}
		}
		p := &changingProvider{onConfirm: func() {}}
		p.staged, p.current = stagedAudio(t), &Candidate{ID: "new", Title: "Movie", Extension: "ogg"}
		confirms := 1
		if when != "confirm" {
			p.onSelect = func(Target) { add() }
			confirms = 0
		} else {
			p.onConfirm = add
		}
		s, cfg := newTestServer(t, silo, p, nil)
		if err := s.ConfigureLocal(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		r := s.Execute(ctx, "sync", nil)
		if !hasAction(r.Rows, action) || p.calls.Load() != 0 || p.confirms != confirms {
			t.Fatalf("added during %s: %d downloads, %d confirmed: %+v", when, p.calls.Load(), p.confirms, r.Rows)
		}
	}
}

// Later seasons are reported as the folders are after a download, also when
// the download failed and nothing was published.
func TestFolderChangedDuringDownloadIsReportedForNextSeason(t *testing.T) {
	for name, tc := range folderChanges {
		for _, fetchErr := range []error{nil, errors.New("no audio")} {
			t.Run(fmt.Sprint(name, " ", fetchErr), func(t *testing.T) {
				ctx := context.Background()
				silo := newFakeSilo(t, "series")
				show := silo.addSeries("series:1", "Show", "100")
				// Season 2 needs no download, so only the scan speaks for it.
				if err := os.WriteFile(filepath.Join(silo.addSeason(show, 2), "theme.mp3"), []byte("mine"), 0644); err != nil {
					t.Fatal(err)
				}
				anime := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t), fetchErr: fetchErr}
				anime.onFetch = func() {
					if err := tc.change(show.dir); err != nil {
						t.Error(err)
					}
				}
				s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
				if err := s.ConfigureLocal(ctx, cfg); err != nil {
					t.Fatal(err)
				}
				r := s.Execute(ctx, "sync", nil)
				if anime.calls.Load() != 1 || r.Downloaded != 0 || rowsWith(r, 2, tc.action, tc.reason) != 1 {
					t.Fatalf("season 2 is not %s with %q: %+v", tc.action, tc.reason, r.Rows)
				}
			})
		}
	}
}

// A link known to be dead needs no new folder read when nothing would be
// asked about it. If it is still to be confirmed, a changed folder stops that
// request too.
func TestDeadLinkAfterFolderChange(t *testing.T) {
	for _, confirms := range []bool{false, true} {
		s, cfg, links, silo := deadLinkServer(t)
		silo.noListing = true // or the second run notices before it scans
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		dir := silo.addMovie("m3", "Movie 3").dir
		links.links["m3"], links.fails["lost"] = "lost", goneVideo()
		change := func() {}
		var p Provider = &selectHook{links, func(target Target) {
			if target.Item.ID == "m3" {
				change()
			}
		}}
		if !confirms {
			// Hides Confirm.
			p = struct{ Provider }{p}
		}
		s, _ = newTestServer(t, silo, p, nil)
		if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if r := syncOnce(s); rowOf(t, r, "m3").Action != "download_failed" || links.took() != "gone good lost" {
			t.Fatalf("first run: %+v", r.Rows)
		}
		change = func() {
			if err := os.WriteFile(filepath.Join(dir, "new.mkv"), nil, 0644); err != nil {
				t.Error(err)
			}
		}
		before := links.confirms
		row := rowOf(t, syncOnce(s), "m3")
		want, reason, asked := "download_failed", "removed or is private", 0
		if confirms {
			// Movie 1 is confirmed; its folder did not change.
			want, reason, asked = "refused", "unknown video", 1
		}
		if row.Action != want || !strings.Contains(row.Reason, reason) || links.took() != "" || links.confirms != before+asked {
			t.Fatalf("confirms %v: %d confirmed, %+v", confirms, links.confirms-before, row)
		}
	}
}

// With Silo's catalog listing a run first looks at the listed items without
// changing anything. A folder that changes then is refused by the full read
// that follows: nothing is downloaded into it or removed from it.
func TestFolderChangedDuringListingPass(t *testing.T) {
	for _, change := range []bool{false, true} {
		for _, removes := range []bool{false, true} {
			t.Run(fmt.Sprintf("change %v, removes %v", change, removes), func(t *testing.T) {
				ctx := context.Background()
				silo := newFakeSilo(t, "series")
				show := silo.addSeries("series:1", "Show", "100")
				both := []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}
				// The second run has one theme more or one less to keep.
				first, second := both[:1], both
				if removes {
					first, second = both, both[:1]
				}
				anime := &fakeProvider{claims: map[string]bool{"series:1": true}, candidates: first, staged: stagedAudio(t)}
				s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
				cfg.Redownload = ptr(true)
				if err := s.ConfigureLocal(ctx, cfg); err != nil {
					t.Fatal(err)
				}
				if r := s.Execute(ctx, "sync", nil); r.Downloaded != len(first) {
					t.Fatalf("first run: %+v", r)
				}
				before := themeFiles(t, filepath.Join(show.dir, "Season 01"))

				var read, listed atomic.Bool
				silo.mu.Lock()
				silo.served = func(path string) {
					if strings.HasPrefix(path, "/admin/items/series:1/") {
						read.Store(true)
					}
				}
				silo.mu.Unlock()
				anime.onSelect = func(Target) {
					if read.Load() || listed.Swap(true) {
						return
					}
					anime.candidates = second
					if change {
						if err := os.WriteFile(filepath.Join(show.dir, "new.mkv"), nil, 0644); err != nil {
							t.Error(err)
						}
					}
				}
				fetched := anime.calls.Load()
				r := s.Execute(ctx, "sync", nil)
				if !listed.Load() || !read.Load() {
					t.Fatalf("asked before the full read: %v, read in full: %v", listed.Load(), read.Load())
				}
				files := themeFiles(t, filepath.Join(show.dir, "Season 01"))
				if !change {
					if len(files) != len(second) || hasAction(r.Rows, "removed") != removes {
						t.Fatalf("unchanged folder: %v %+v", files, r.Rows)
					}
					return
				}
				refused := slices.ContainsFunc(r.Rows, func(row Row) bool {
					return row.Action == "refused" && row.Reason == "unknown video beneath media owner"
				})
				if !slices.Equal(files, before) || anime.calls.Load() != fetched || r.Downloaded != 0 || hasAction(r.Rows, "removed") || !refused {
					t.Fatalf("changed folder: %v, %d fetched, %+v", files, anime.calls.Load()-fetched, r.Rows)
				}
			})
		}
	}
}

// selectHook runs onSelect before a link is selected.
type selectHook struct {
	*linkProvider
	onSelect func(Target)
}

func (p *selectHook) Select(ctx context.Context, t Target) ([]Candidate, error) {
	p.onSelect(t)
	return p.linkProvider.Select(ctx, t)
}
