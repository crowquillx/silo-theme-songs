package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// A title deleted with its folder and added again at the same path gets a
// theme again, whether or not Silo gives it a new ID.
func TestReaddedTitleGetsThemeAgain(t *testing.T) {
	for _, id := range []string{"movie:1", "movie:2"} {
		t.Run(id, func(t *testing.T) {
			ctx := context.Background()
			silo := newFakeSilo(t, "movies")
			movie := silo.addMovie("movie:1", "Movie")
			p := &fakeProvider{staged: stagedAudio(t)}
			s, cfg := newTestServer(t, silo, p, nil)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 {
				t.Fatalf("first run: %+v", r)
			}

			if err := os.RemoveAll(movie.dir); err != nil {
				t.Fatal(err)
			}
			silo.items, silo.owners, silo.visible = nil, map[string]string{}, map[string]bool{}
			silo.addMovie(id, "Movie")
			r := s.Execute(ctx, "sync", nil)
			if r.Downloaded != 1 || r.State != "complete" {
				t.Fatalf("run after adding it again: %+v", r)
			}
			if files := themeFiles(t, movie.dir); len(files) != 1 {
				t.Fatalf("files %v", files)
			}
			records := s.general.engine.Records()
			if len(records) != 1 || records[0].OwnerID != id || records[0].Status != engine.Discovered {
				t.Fatalf("records %+v", records)
			}
		})
	}
}

// The theme of a series without season folders is checked against the catalog
// too. Forgetting it must end that check, not report the old destination.
func TestReaddedFlatSeriesGetsThemeAgain(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	addFlat := func(id string) *fakeItem {
		series := silo.addSeries(id, "Show", "100")
		video := filepath.Join(series.dir, "e1.mkv")
		if err := os.Rename(series.videos[0].path, video); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(series.dir, "Season 01")); err != nil {
			t.Fatal(err)
		}
		series.videos[0].path = video
		return series
	}
	series := addFlat("series:1")
	anime := &fakeProvider{claims: map[string]bool{"series:1": true, "series:2": true}, candidates: []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}}, staged: stagedAudio(t)}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	cfg.Policy.FlatFallback = true
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 {
		t.Fatalf("first run: %+v", r)
	}
	if !s.anime.engine.Records()[0].Destination.Fallback {
		t.Fatal("not a fallback destination")
	}

	if err := os.RemoveAll(series.dir); err != nil {
		t.Fatal(err)
	}
	silo.items, silo.owners, silo.visible = nil, map[string]string{}, map[string]bool{}
	addFlat("series:2")
	r := s.Execute(ctx, "sync", nil)
	if r.Downloaded != 1 || r.State != "complete" {
		t.Fatalf("run after adding it again: %+v", r)
	}
	if files := themeFiles(t, series.dir); len(files) != 1 {
		t.Fatalf("files %v", files)
	}
}

// A run forgets a title that is gone, and a later one handles it as new when
// it comes back.
func TestDeletedTitleIsForgotten(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	movie := silo.addMovie("movie:1", "Movie")
	other := silo.addMovie("movie:2", "Other")
	p := &fakeProvider{staged: stagedAudio(t)}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
		t.Fatalf("first run: %+v", r)
	}

	if err := os.RemoveAll(movie.dir); err != nil {
		t.Fatal(err)
	}
	silo.items = []*fakeItem{other}
	if r := s.Execute(ctx, "sync", nil); r.State != "complete" || len(r.Errors) > 0 {
		t.Fatalf("run without the title: %+v", r)
	}
	if records := s.general.engine.Records(); len(records) != 1 || records[0].OwnerID != "movie:2" {
		t.Fatalf("records %+v", records)
	}

	silo.visible["movie:1"] = false
	silo.addMovie("movie:1", "Movie")
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 || r.State != "complete" {
		t.Fatalf("run after adding it again: %+v", r)
	}
	if files := themeFiles(t, movie.dir); len(files) != 1 {
		t.Fatalf("files %v", files)
	}
}

// Themes on a disk that is not mounted are still managed when it returns.
func TestUnmountedLibraryKeepsItsThemes(t *testing.T) {
	for _, mountPoint := range []bool{true, false} {
		ctx := context.Background()
		silo := newFakeSilo(t, "movies")
		movie := silo.addMovie("movie:1", "Movie")
		p := &fakeProvider{staged: stagedAudio(t)}
		s, cfg := newTestServer(t, silo, p, nil)
		if err := s.ConfigureLocal(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 {
			t.Fatalf("first run: %+v", r)
		}
		away := silo.root + "-away"
		if err := os.Rename(silo.root, away); err != nil {
			t.Fatal(err)
		}
		if mountPoint {
			if err := os.Mkdir(silo.root, 0755); err != nil {
				t.Fatal(err)
			}
		}
		silo.items = nil
		s.Execute(ctx, "sync", nil)
		if records := s.general.engine.Records(); len(records) != 1 || records[0].Status != engine.Discovered {
			t.Fatalf("mount point %v: records %+v", mountPoint, records)
		}
		if mountPoint {
			if err := os.Remove(silo.root); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(away, silo.root); err != nil {
			t.Fatal(err)
		}
		silo.items = []*fakeItem{movie}
		if r := s.Execute(ctx, "sync", nil); r.State != "complete" || r.Downloaded != 0 || !hasAction(r.Rows, "discovered") {
			t.Fatalf("mount point %v: run after it returned: %+v", mountPoint, r)
		}
	}
}

func TestFolderDeleted(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"media/Kept", "media/Show/Season 02", "media/disk/", "media/nested/Kept"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	roots := []string{"/srv", "/srv/nested", "/srv/offline"}
	for path, want := range map[string]bool{
		"Movie":          true,
		"Show/Season 01": true,
		"Gone/Season 01": true,
		"nested/Movie":   true,
		"Kept":           false,
		// An empty mount point inside the library.
		"disk/Movie": false,
		// A nested library folder that is gone as a whole.
		"offline/Movie": false,
		"offline":       false,
	} {
		rec := engine.Record{ServerPath: filepath.Join("/srv", path), LocalPath: filepath.Join(base, "media", path)}
		if got := folderDeleted(roots, rec); got != want {
			t.Errorf("%s: deleted=%v, want %v", path, got, want)
		}
	}
	// Without a library folder to look at, nothing proves a deletion.
	gone := engine.Record{ServerPath: "/srv/Movie", LocalPath: filepath.Join(base, "media", "Movie")}
	if folderDeleted(nil, gone) || folderDeleted([]string{"/other"}, gone) {
		t.Error("deleted outside every library folder")
	}
	// A mapping below the library folder hides where that folder is.
	if folderDeleted(roots, engine.Record{ServerPath: "/srv/Movie", LocalPath: filepath.Join(base, "media", "elsewhere")}) {
		t.Error("deleted through a mapping below the library folder")
	}
}
