package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The seasons of a series share one read of its folders. Whatever changes
// after that read, publishing proves the folders again and writes nothing.
func TestFolderChangedAfterScanIsNotPublished(t *testing.T) {
	changes := map[string]func(show string) error{
		"unknown video":     func(show string) error { return os.WriteFile(filepath.Join(show, "Season 02", "new.mkv"), nil, 0644) },
		"catalog file gone": func(show string) error { return os.Remove(filepath.Join(show, "Season 02", "e1.mkv")) },
		"symlink":           func(show string) error { return os.Symlink(show, filepath.Join(show, "link")) },
		"ignore file":       func(show string) error { return os.WriteFile(filepath.Join(show, ".nomedia"), nil, 0644) },
	}
	for name, change := range changes {
		for _, when := range []string{"before the download", "during the download"} {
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
						if err := change(show.dir); err != nil {
							t.Error(err)
						}
					}
				}
				if when == "during the download" {
					anime.onFetch = once
				} else {
					anime.onSelect = func(target Target) {
						if target.Season != nil {
							once()
						}
					}
				}
				s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
				if err := s.ConfigureLocal(ctx, cfg); err != nil {
					t.Fatal(err)
				}
				r := s.Execute(ctx, "sync", nil)
				if !changed || r.Downloaded != 0 || !hasAction(r.Rows, "refused") {
					t.Fatalf("published after a change: %+v", r)
				}
				for _, season := range []string{"Season 01", "Season 02"} {
					if entries, _ := os.ReadDir(filepath.Join(show.dir, season, "theme-music")); len(entries) != 0 {
						t.Fatalf("wrote to a changed folder: %v", entries)
					}
				}
				// The first download made the run read the folders again, so
				// season 2 is refused without one.
				if n := anime.calls.Load(); n != 1 {
					t.Fatalf("%d downloads", n)
				}
			})
		}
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

// A theme the user adds after the scan is seen before the link is confirmed,
// and one added while a link is replaced is seen before the download.
func TestThemeAddedAroundConfirmIsPreserved(t *testing.T) {
	for _, when := range []string{"select", "confirm"} {
		ctx := context.Background()
		silo := newFakeSilo(t, "movies")
		dir := silo.addMovie("1", "Movie").dir
		add := func() {
			if err := os.WriteFile(filepath.Join(dir, "theme.mp3"), []byte("mine"), 0644); err != nil {
				t.Error(err)
			}
		}
		p := &changingProvider{onConfirm: func() {}}
		p.staged, p.current = stagedAudio(t), &Candidate{ID: "new", Title: "Movie", Extension: "ogg"}
		confirms := 1
		if when == "select" {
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
		if !hasAction(r.Rows, "preserved") || p.calls.Load() != 0 || p.confirms != confirms {
			t.Fatalf("added during %s: %d downloads, %d confirmed: %+v", when, p.calls.Load(), p.confirms, r.Rows)
		}
	}
}
