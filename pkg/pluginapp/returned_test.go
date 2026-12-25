package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// A theme the user edited stays theirs when its folder goes away and returns,
// whether the edit was noticed before or happened meanwhile.
func TestReturnedEditedThemeStaysProtected(t *testing.T) {
	ctx := context.Background()
	for name, noticed := range map[string]bool{"noticed before": true, "edited while away": false} {
		t.Run(name, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			movie := silo.addMovie("movie:1", "Movie")
			silo.addMovie("movie:2", "Other")
			s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			s.Execute(ctx, "sync", nil)
			path := filepath.Join(movie.dir, "theme-music", themeFiles(t, movie.dir)[0])
			edit := func() {
				if err := os.WriteFile(path, []byte("my own edit"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if noticed {
				edit()
				s.Execute(ctx, "sync", nil)
			}
			away(t, s, silo, movie)()
			if !noticed {
				edit()
			}
			// Opening the state again shows that the note was saved.
			cfg.Redownload, cfg.ThemeLoudness = ptr(true), "-20"
			if err := s.ConfigureLocal(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			for _, row := range s.Execute(ctx, "preview", nil).Rows {
				if row.ItemID == "movie:1" && row.Action != "would_adopt" {
					t.Errorf("preview: %+v", row)
				}
			}
			for range 2 {
				r := s.Execute(ctx, "sync", nil)
				data, err := os.ReadFile(path)
				if err != nil || string(data) != "my own edit" {
					t.Fatalf("edited theme: %q, %v; %+v", data, err, r)
				}
				records := s.general.engine.RecordsAt(movie.dir)
				if len(records) != 1 || records[0].Status != engine.Protected || !hasAction(r.Rows, "protected") {
					t.Fatalf("records %+v, %+v", records, r)
				}
			}
		})
	}
}

// A returned series keeps the source that saved its themes, also when
// AnimeThemes has come to claim it or no longer does.
func TestReturnedSeriesKeepsItsSource(t *testing.T) {
	ctx := context.Background()
	for _, byAnime := range []bool{false, true} {
		silo := newFakeSilo(t, "series")
		series := silo.addSeries("series:1", "Show", "100")
		silo.addSeries("series:2", "Other", "200")
		anime := &fakeProvider{claims: map[string]bool{"series:1": byAnime}, candidates: []Candidate{{ID: "animethemes-1-2", Title: "OP1", Extension: "ogg"}}, staged: stagedAudio(t)}
		s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, anime)
		if err := s.ConfigureLocal(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		s.Execute(ctx, "sync", nil)
		away(t, s, silo, series)()
		anime.claims["series:1"] = !byAnime
		r := s.Execute(ctx, "sync", nil)
		if r.Downloaded != 0 || s.anime.engine.Manages("series:1") != byAnime || s.general.engine.Manages("series:1") == byAnime {
			t.Errorf("by AnimeThemes %v: %+v", byAnime, r)
		}
	}
}

// A dry run lists the download for a title added again before any real run.
func TestReaddedTitlePreview(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	movie := silo.addMovie("movie:1", "Movie")
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	s.Execute(ctx, "sync", nil)
	if err := os.RemoveAll(movie.dir); err != nil {
		t.Fatal(err)
	}
	silo.items, silo.owners, silo.visible = nil, map[string]string{}, map[string]bool{}
	silo.addMovie("movie:1", "Movie")
	if r := s.Execute(ctx, "preview", nil); !hasAction(r.Rows, "would_download") || hasAction(r.Rows, "discovered") {
		t.Fatalf("preview: %+v", r)
	}
	if len(s.general.engine.Records()) != 1 {
		t.Fatal("the preview changed the records")
	}
}
