package pluginapp

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// away moves a title's folder out of its library, as when one disk of a pool
// is lost: the library and its other titles stay. It runs once meanwhile and
// returns a function that brings the folder back.
func away(t *testing.T, s *Server, silo *fakeSilo, item *fakeItem) func() {
	t.Helper()
	hidden := filepath.Join(t.TempDir(), "away")
	if err := os.Rename(item.dir, hidden); err != nil {
		t.Fatal(err)
	}
	items := silo.items
	silo.items = nil
	for _, v := range items {
		if v != item {
			silo.items = append(silo.items, v)
		}
	}
	if r := s.Execute(context.Background(), "sync", nil); r.State != "complete" {
		t.Fatalf("run without the folder: %+v", r)
	}
	if s.general.engine.Manages(item.id) {
		t.Fatal("still managed while away")
	}
	return func() {
		if err := os.Rename(hidden, item.dir); err != nil {
			t.Fatal(err)
		}
		silo.items = items
	}
}

// Themes on a disk that looked deleted are managed again once it is back.
func TestReturnedFolderIsManagedAgain(t *testing.T) {
	ctx := context.Background()
	for name, p := range map[string]interface {
		Provider
		downloads() int32
	}{
		"plain":  &fakeProvider{staged: stagedAudio(t)},
		"lookup": &lookupProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}},
	} {
		t.Run(name, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			movie := silo.addMovie("movie:1", "Movie")
			silo.addMovie("movie:2", "Other")
			s, cfg := newTestServer(t, silo, p, nil)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if r := s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
				t.Fatalf("first run: %+v", r)
			}
			before := s.general.engine.RecordsAt(movie.dir)
			away(t, s, silo, movie)()

			if r := s.Execute(ctx, "preview", nil); !hasAction(r.Rows, "would_adopt") || s.general.engine.Manages("movie:1") {
				t.Fatalf("preview: %+v", r)
			}
			r := s.Execute(ctx, "sync", nil)
			if r.Downloaded != 0 || r.State != "complete" || p.downloads() != 2 || hasAction(r.Rows, "preserved") {
				t.Fatalf("run after it returned: %+v", r)
			}
			after := s.general.engine.RecordsAt(movie.dir)
			if len(after) != 1 || len(before) != 1 {
				t.Fatalf("records before %+v after %+v", before, after)
			}
			// Only the times and the count of checks may differ.
			after[0].Updated, after[0].LastAttempt = before[0].Updated, before[0].LastAttempt
			after[0].Attempts, after[0].ScanRequests = before[0].Attempts, before[0].ScanRequests
			if after[0] != before[0] {
				t.Fatalf("record %+v, was %+v", after[0], before[0])
			}
			if r := s.Execute(ctx, "sync", nil); r.Downloaded != 0 || r.State != "complete" {
				t.Fatalf("later run: %+v", r)
			}
		})
	}
}

func (f *fakeProvider) downloads() int32 { return f.calls.Load() }

// A returned theme follows the settings like any other managed theme.
func TestReturnedThemeFollowsTheSettings(t *testing.T) {
	ctx := context.Background()
	for _, redownload := range []bool{false, true} {
		for _, change := range []string{"source", "volume"} {
			silo := newFakeSilo(t, "movies")
			movie := silo.addMovie("movie:1", "Movie")
			silo.addMovie("movie:2", "Other")
			p := &fakeProvider{staged: stagedAudio(t)}
			s, cfg := newTestServer(t, silo, p, nil)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			s.Execute(ctx, "sync", nil)
			old := themeFiles(t, movie.dir)
			away(t, s, silo, movie)()

			cfg.Redownload = ptr(redownload)
			want := "discovered"
			if change == "source" {
				p.candidates = []Candidate{{ID: "other", Title: "Other", Extension: "ogg"}}
				want = "selection_changed"
			} else {
				cfg.ThemeLoudness = "-20"
			}
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			planned := s.Execute(ctx, "preview", nil)
			if redownload {
				if !hasAction(planned.Rows, "would_download") || !hasAction(planned.Rows, "would_remove") {
					t.Fatalf("%s: preview: %+v", change, planned)
				}
			} else if hasAction(planned.Rows, "would_download") || hasAction(planned.Rows, "selection_changed") != (change == "source") {
				t.Fatalf("%s: preview: %+v", change, planned)
			}
			r := s.Execute(ctx, "sync", nil)
			files := themeFiles(t, movie.dir)
			if redownload {
				if !hasAction(r.Rows, "removed") || len(files) != 1 || files[0] == old[0] {
					t.Fatalf("%s: not replaced: files %v, %+v", change, files, r)
				}
			} else if !hasAction(r.Rows, want) || r.Downloaded != 0 || len(files) != 1 || files[0] != old[0] {
				t.Fatalf("%s: want %s: files %v, %+v", change, want, files, r)
			}
		}
	}
}

// Anything that does not prove the folder's audio is the plugin's leaves it
// to the user.
func TestReturnedFolderWithOtherAudioIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	marker := ".silo-theme-download-owner.json"
	for name, change := range map[string]func(dir string) error{
		"user theme beside it": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "theme-music", "mine.mp3"), []byte("mine"), 0644)
		},
		"user theme in the root": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "theme.mp3"), []byte("mine"), 0644)
		},
		"no marker": func(dir string) error { return os.Remove(filepath.Join(dir, marker)) },
		"marker of another title": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, marker), []byte(`{"protocol":1,"provider":"general","owner_id":"movie:9"}`), 0600)
		},
		"marker of another source": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, marker), []byte(`{"protocol":1,"provider":"animethemes","owner_id":"movie:1"}`), 0600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			movie := silo.addMovie("movie:1", "Movie")
			silo.addMovie("movie:2", "Other")
			s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
			cfg.Redownload = ptr(true)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			s.Execute(ctx, "sync", nil)
			away(t, s, silo, movie)()
			if err := change(movie.dir); err != nil {
				t.Fatal(err)
			}
			files := themeFiles(t, movie.dir)
			r := s.Execute(ctx, "sync", nil)
			if !hasAction(r.Rows, "preserved") || s.general.engine.Manages("movie:1") || len(themeFiles(t, movie.dir)) != len(files) {
				t.Fatalf("run: %+v", r)
			}
		})
	}
}

// A folder can hold several AnimeThemes themes; all of them return.
func TestReturnedSeasonKeepsAllItsThemes(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	series := silo.addSeries("series:1", "Show", "100")
	silo.addSeries("series:2", "Other", "200")
	anime := &fakeProvider{claims: map[string]bool{"series:1": true, "series:2": true}, candidates: []Candidate{{ID: "animethemes-1-2", Title: "OP1", Extension: "ogg"}, {ID: "animethemes-1-23", Title: "ED1", Extension: "ogg"}}, staged: stagedAudio(t)}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 4 {
		t.Fatalf("first run: %+v", r)
	}
	away(t, s, silo, series)()
	if s.anime.engine.Manages("series:1") {
		t.Fatal("still managed while away")
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 0 || r.State != "complete" {
		t.Fatalf("run after it returned: %+v", r)
	}
	got := map[string]engine.Status{}
	for _, rec := range s.anime.engine.RecordsAt(filepath.Join(series.dir, "Season 01")) {
		got[rec.SourceID] = rec.Status
	}
	if len(got) != 2 || got["animethemes-1-2"] != engine.Discovered || got["animethemes-1-23"] != engine.Discovered {
		t.Fatalf("records %v", got)
	}
}

// A dry run lists everything the real run does to a returned folder, and
// leaves its records and files alone.
func TestReturnedFolderPreviewMatchesTheRun(t *testing.T) {
	ctx := context.Background()
	op, ed, added := Candidate{ID: "animethemes-1-2", Title: "OP1", Extension: "ogg"}, Candidate{ID: "animethemes-1-23", Title: "ED1", Extension: "ogg"}, Candidate{ID: "animethemes-1-3", Title: "OP2", Extension: "ogg"}
	for name, test := range map[string]struct {
		candidates []Candidate
		loudness   Loudness
		redownload bool
		preview    map[string]int
		run        map[string]int
	}{
		"nothing changed": {
			candidates: []Candidate{op, ed},
			preview:    map[string]int{"would_adopt": 2},
			run:        map[string]int{"discovered": 2},
		},
		"theme added": {
			candidates: []Candidate{op, ed, added},
			preview:    map[string]int{"would_adopt": 2, "would_download": 1},
			run:        map[string]int{"discovered": 2, "downloaded": 1},
		},
		"theme deselected": {
			candidates: []Candidate{op},
			preview:    map[string]int{"would_adopt": 2, "operator_review": 1},
			run:        map[string]int{"discovered": 1, "operator_review": 1},
		},
		"theme deselected with redownload": {
			candidates: []Candidate{op}, redownload: true,
			preview: map[string]int{"would_adopt": 2, "would_remove": 1},
			run:     map[string]int{"discovered": 1, "removed": 1},
		},
		"volume changed with redownload": {
			candidates: []Candidate{op, ed}, loudness: "-20", redownload: true,
			preview: map[string]int{"would_adopt": 2, "would_download": 2, "would_remove": 2},
			run:     map[string]int{"downloaded": 2, "removed": 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			silo := newFakeSilo(t, "series")
			series := silo.addSeries("series:1", "Show", "100")
			silo.addSeries("series:2", "Other", "200")
			anime := &fakeProvider{claims: map[string]bool{"series:1": true, "series:2": true}, candidates: []Candidate{op, ed}, staged: stagedAudio(t)}
			s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			s.Execute(ctx, "sync", nil)
			away(t, s, silo, series)()
			season := filepath.Join(series.dir, "Season 01")
			old := themeFiles(t, season)

			anime.candidates = test.candidates
			cfg.ThemeLoudness, cfg.Redownload = test.loudness, ptr(test.redownload)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			actions := func(r Report) map[string]int {
				got := map[string]int{}
				for _, row := range r.Rows {
					if row.ItemID == "series:1" {
						got[row.Action]++
					}
				}
				return got
			}
			r := s.Execute(ctx, "preview", nil)
			if got := actions(r); !maps.Equal(got, test.preview) {
				t.Errorf("preview: %v, want %v: %+v", got, test.preview, r.Rows)
			}
			if s.anime.engine.Manages("series:1") || !slices.Equal(themeFiles(t, season), old) {
				t.Error("the preview changed the folder or its records")
			}
			r = s.Execute(ctx, "sync", nil)
			if got := actions(r); !maps.Equal(got, test.run) {
				t.Errorf("run: %v, want %v: %+v", got, test.run, r.Rows)
			}
		})
	}
}
