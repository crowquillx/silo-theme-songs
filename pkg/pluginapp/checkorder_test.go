package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// checkOrderServer returns a server that has saved a theme for each item silo
// has.
func checkOrderServer(t *testing.T, silo *fakeSilo, general *fakeProvider, anime Provider) (*Server, Config) {
	t.Helper()
	general.staged = stagedAudio(t)
	s, cfg := newTestServer(t, silo, general, anime)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(context.Background(), "sync", nil); r.Downloaded == 0 {
		t.Fatalf("first run: %+v", r)
	}
	general.calls.Store(0)
	return s, cfg
}

func onlyItems(ids ...string) map[string][]string { return map[string][]string{"lib": ids} }

// spoilTheme edits the saved theme in a folder.
func spoilTheme(t *testing.T, dir string) {
	t.Helper()
	names := themeFiles(t, dir)
	if len(names) != 1 {
		t.Fatalf("themes in %s: %v", dir, names)
	}
	if err := os.WriteFile(filepath.Join(dir, "theme-music", names[0]), []byte("edited by someone else"), 0644); err != nil {
		t.Fatal(err)
	}
}

func themeStatus(src *source, dir string) (out []engine.Status) {
	for _, r := range src.engine.RecordsAt(dir) {
		out = append(out, r.Status)
	}
	return out
}

// replaceItem makes Silo list the files of an item under a new ID.
func (f *fakeSilo) replaceItem(old, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.item(old)
	item.id = id
	for owner, dir := range f.owners {
		if rest, ok := strings.CutPrefix(owner, old); ok {
			delete(f.owners, owner)
			f.owners[id+rest] = dir
		}
	}
}

// A new item's theme does not wait for the check of the others, which still
// happens in the same run. A full run checks first.
func TestNewItemsDownloadBeforeOtherThemesAreChecked(t *testing.T) {
	for _, full := range []bool{false, true} {
		silo := newFakeSilo(t, "movies")
		old := silo.addMovie("movie:1", "Old")
		p := &fakeProvider{}
		s, _ := checkOrderServer(t, silo, p, nil)
		spoilTheme(t, old.dir)
		silo.addMovie("movie:2", "New")
		var during []engine.Status
		p.onFetch = func() { during = themeStatus(s.general, old.dir) }
		only, want := onlyItems("movie:2"), engine.Discovered
		if full {
			only, want = nil, engine.Protected
		}
		r := s.Execute(context.Background(), "sync", only)
		if r.Downloaded != 1 || !slices.Equal(during, []engine.Status{want}) {
			t.Fatalf("full=%v: old theme %v during the download, want %s: %+v", full, during, want, r)
		}
		if got := themeStatus(s.general, old.dir); !slices.Equal(got, []engine.Status{engine.Protected}) || len(r.Errors) != 1 || r.State != "needs_attention" {
			t.Fatalf("full=%v: edited theme %v not reported: %+v", full, got, r)
		}
	}
}

// Silo can give the files of an item a new ID. The themes the old item has
// in those folders are checked before anything is downloaded there.
func TestThemesInANewItemsFolderAreCheckedFirst(t *testing.T) {
	silo := newFakeSilo(t, "series")
	show := silo.addSeries("series:1", "Show", "100")
	anime := &fakeProvider{staged: stagedAudio(t), claims: map[string]bool{"series:1": true, "series:2": true}, candidates: []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}}}
	s, _ := checkOrderServer(t, silo, &fakeProvider{}, anime)
	season := filepath.Join(show.dir, "Season 01")
	spoilTheme(t, season)
	silo.replaceItem("series:1", "series:2")
	anime.calls.Store(0)
	anime.candidates = []Candidate{{ID: "op2", Title: "OP2", Extension: "ogg"}}
	r := s.Execute(context.Background(), "sync", onlyItems("series:2"))
	if anime.calls.Load() != 0 || !hasAction(r.Rows, "destination_unconfirmed") {
		t.Fatalf("downloaded beside an edited theme: %+v", r)
	}
	if got := themeStatus(s.anime, season); !slices.Equal(got, []engine.Status{engine.Protected}) || len(r.Errors) != 1 {
		t.Fatalf("theme %v, report %+v", got, r)
	}
}

// A theme in the series folder plays for its seasons too, so it is checked
// before a season of the series gets a theme, whichever item it belongs to.
func TestSeriesThemeIsCheckedBeforeItsSeasons(t *testing.T) {
	silo := newFakeSilo(t, "series")
	show := silo.addSeries("series:1", "Show", "100")
	general := &fakeProvider{}
	anime := &fakeProvider{staged: stagedAudio(t), claims: map[string]bool{"series:2": true}, candidates: []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}}}
	s, _ := checkOrderServer(t, silo, general, anime)
	spoilTheme(t, show.dir)
	silo.replaceItem("series:1", "series:2")
	var during []engine.Status
	anime.onFetch = func() { during = themeStatus(s.general, show.dir) }
	r := s.Execute(context.Background(), "sync", onlyItems("series:2"))
	if r.Downloaded != 1 || !slices.Equal(during, []engine.Status{engine.Protected}) {
		t.Fatalf("series theme %v during the download: %+v", during, r)
	}
}

// The themes an item already has are checked first where its files no longer
// are, too.
func TestThemesOfAMovedItemAreCheckedFirst(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	movie := silo.addMovie("movie:1", "Old folder")
	p := &fakeProvider{}
	s, _ := checkOrderServer(t, silo, p, nil)
	old := movie.dir
	spoilTheme(t, old)
	dir := filepath.Join(silo.root, "New folder")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "movie.mkv")
	if err := os.Rename(movie.videos[0].path, video); err != nil {
		t.Fatal(err)
	}
	silo.mu.Lock()
	movie.dir, movie.videos[0].path, silo.owners["movie:1"] = dir, video, dir
	silo.mu.Unlock()
	var during []engine.Status
	p.onFetch = func() { during = themeStatus(s.general, old) }
	r := s.Execute(context.Background(), "sync", onlyItems("movie:1"))
	if r.Downloaded != 1 || !slices.Equal(during, []engine.Status{engine.Protected}) || len(r.Errors) != 1 {
		t.Fatalf("old theme %v during the download: %+v", during, r)
	}
}

// A folder takes its next theme only once Silo lists the last one. A new
// item's folder learns that before its downloads, so it can take the next.
func TestNewItemsFolderTakesItsNextTheme(t *testing.T) {
	silo := newFakeSilo(t, "series")
	silo.scanDiscovers = false
	silo.addSeries("series:1", "Show", "100")
	anime := &fakeProvider{staged: stagedAudio(t), claims: map[string]bool{"series:1": true}, candidates: []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}}
	s, cfg := checkOrderServer(t, silo, &fakeProvider{}, anime)
	silo.mu.Lock()
	silo.visible["series:1:s1"] = true
	silo.mu.Unlock()
	ageAttempts(t, s, cfg)
	r := s.Execute(context.Background(), "sync", onlyItems("series:1"))
	if r.Downloaded != 1 || anime.calls.Load() != 2 {
		t.Fatalf("second theme not saved: %+v", r)
	}
}

// ageAttempts makes every theme's next look for it in Silo due.
func ageAttempts(t *testing.T, s *Server, cfg Config) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(cfg.StateDir, "*", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join(cfg.StateDir, "state.json"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		today, old := time.Now().UTC().Format(`"last_attempt":"2006-01-02`), `"last_attempt":"2020-01-02`
		if err := os.WriteFile(file, []byte(strings.ReplaceAll(string(data), today, old)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

// A run stopped before it has checked the other themes does not count: its
// items stay unread, and the next run for new items makes up for the checks.
func TestStoppedRunLeavesItsChecksToTheNext(t *testing.T) {
	for _, when := range []string{"download", "check"} {
		t.Run(when, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			silo.scanDiscovers = false
			old := silo.addMovie("movie:1", "Old")
			p := &fakeProvider{}
			s, cfg := checkOrderServer(t, silo, p, nil)
			ageAttempts(t, s, cfg) // the check of the old theme asks Silo
			silo.addMovie("movie:2", "New")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if when == "download" {
				p.onFetch = cancel
			} else {
				silo.mu.Lock()
				silo.served = func(path string) {
					if path == "/catalog/items/movie:1" {
						cancel()
					}
				}
				silo.mu.Unlock()
			}
			r := s.Execute(ctx, "sync", onlyItems("movie:2"))
			if r.State != "cancelled" || p.calls.Load() != 1 || knows(cfg, "movie:2") {
				t.Fatalf("stopped run: %+v, movie known: %v", r, knows(cfg, "movie:2"))
			}
			spoilTheme(t, old.dir)
			r = s.Execute(context.Background(), "sync", onlyItems("movie:2"))
			if got := themeStatus(s.general, old.dir); !slices.Equal(got, []engine.Status{engine.Protected}) || !knows(cfg, "movie:2") {
				t.Fatalf("next run: old theme %v, %+v", got, r)
			}
			if got := themeStatus(s.general, filepath.Join(silo.root, "New")); len(got) != 1 {
				t.Fatalf("new theme: %v", got)
			}
		})
	}
}
