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
