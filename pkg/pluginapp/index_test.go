package pluginapp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// A library checked with an index must give the report a scan of every file
// gives, row for row.
func TestReportSameWithIndex(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "mixed")
	claims := map[string]bool{}
	for i := range 6 {
		id := fmt.Sprint("series:", i)
		silo.addSeries(id, fmt.Sprint("Show ", i), "1")
		claims[id] = i%2 == 0
		silo.addMovie(fmt.Sprint("movie:", i), fmt.Sprint("Film ", i))
	}
	write := func(path string) {
		t.Helper()
		if e := os.WriteFile(path, []byte("x"), 0644); e != nil {
			t.Fatal(e)
		}
	}
	// Film 0 and Film 1 share a folder, Film 2 has an unknown video, Film 3 a
	// theme of the user's, and Show 1 a file Silo still lists that is gone.
	shared := filepath.Join(silo.item("movie:0").dir, "other.mkv")
	write(shared)
	silo.item("movie:1").videos[0].path = shared
	write(filepath.Join(silo.item("movie:2").dir, "extra.mkv"))
	write(filepath.Join(silo.item("movie:3").dir, "theme.mp3"))
	if e := os.Remove(silo.item("series:1").videos[0].path); e != nil {
		t.Fatal(e)
	}
	stage := stagedAudio(t)
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stage}, &fakeProvider{staged: stage, claims: claims})
	cfg.AnimeLibraryIDs = []string{"lib"}
	if e := s.ConfigureLocal(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	compare := func(want ...string) {
		t.Helper()
		libs, e := s.client.Libraries(ctx)
		if e != nil {
			t.Fatal(e)
		}
		inv, e := s.client.Inventory(ctx, libs[0])
		if e != nil {
			t.Fatal(e)
		}
		check := func(inv siloapi.Inventory) Report {
			report := Report{Rows: []Row{}}
			r := &run{ctx: ctx, mode: "preview", preview: true, cfg: s.cfg, api: s.client, report: &report}
			r.cfg.Policy = r.cfg.policy(libs)
			s.planAnime(r, inv, s.general, s.anime)
			for _, item := range inv.Items {
				s.processItem(r, inv, item, s.general, s.anime)
			}
			report.finish()
			return report
		}
		scanned := check(inv)
		inv.Index()
		if indexed := check(inv); !reflect.DeepEqual(indexed, scanned) {
			t.Fatalf("indexed %+v\nscanned %+v", indexed, scanned)
		}
		for _, action := range want {
			if !hasAction(scanned.Rows, action) {
				t.Fatalf("no %s row in %+v", action, scanned.Rows)
			}
		}
	}
	s.Execute(ctx, "preview", nil) // opens AnimeThemes, which the comparison needs
	compare("would_download", "refused", "preserved")
	if r := s.Execute(ctx, "sync", nil); r.Downloaded == 0 {
		t.Fatalf("nothing downloaded: %+v", r)
	}
	compare("discovered", "refused", "preserved")
}

// Files read again for one item replace that item's files in an indexed
// inventory, and the other items' files stay.
func TestRereadItemIgnoresOldIndex(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	first := silo.addMovie("movie:1", "First")
	silo.addMovie("movie:2", "Second")
	s, cfg := newTestServer(t, silo, &fakeProvider{}, nil)
	if e := s.ConfigureLocal(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	libs, e := s.client.Libraries(ctx)
	if e != nil {
		t.Fatal(e)
	}
	inv, e := s.client.Inventory(ctx, libs[0])
	if e != nil {
		t.Fatal(e)
	}
	inv.Index()
	old := first.videos[0].path
	// The same number of files, so only the new slice tells them apart.
	first.videos[0].path = filepath.Join(first.dir, "new.mkv")
	fresh, _, e := rereadItem(&run{ctx: ctx, api: s.client}, inv, inv.Items[0], nil)
	if e != nil {
		t.Fatal(e)
	}
	paths := func(files []siloapi.Membership) (out []string) {
		for _, f := range files {
			out = append(out, f.Path)
		}
		return
	}
	want := []string{first.videos[0].path}
	if got := paths(fresh.ItemFiles("movie:1")); !slices.Equal(got, want) {
		t.Fatalf("item files %v", got)
	}
	if got := paths(fresh.FilesWithin(first.dir)); !slices.Equal(got, want) {
		t.Fatalf("folder files %v", got)
	}
	if len(fresh.ItemFiles("movie:2")) != 1 || !slices.Equal(paths(inv.ItemFiles("movie:1")), []string{old}) {
		t.Fatal("other files changed")
	}
}

// A run must index a library before anything looks files up in it, planning
// the AnimeThemes requests included. Else the time grows with the square of
// the library again, which no small library would show.
func TestRunNeverScansLibrary(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	silo.addSeries("series:1", "First", "1")
	silo.addSeries("series:2", "Second", "2")
	s, cfg := newTestServer(t, silo, &fakeProvider{}, &fakeProvider{claims: map[string]bool{"series:1": true}})
	cfg.AnimeLibraryIDs = []string{"lib"}
	if e := s.ConfigureLocal(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	before := siloapi.Scans.Load()
	r := s.Execute(ctx, "preview", nil)
	if len(r.Rows) != 2 || !hasAction(r.Rows, "would_download") {
		t.Fatalf("%+v", r)
	}
	if n := siloapi.Scans.Load() - before; n != 0 {
		t.Fatalf("%d lookups scanned the whole library", n)
	}
}
