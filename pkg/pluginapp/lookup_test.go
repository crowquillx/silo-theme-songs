package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// Audio the user added settles an item, so its theme is not looked up. An
// item that needs no lookup keeps the row it had.
func TestUserAudioSkipsTheLookup(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	for id, title := range map[string]string{"1": "Theme file", "2": "Theme folder", "3": "No lookup", "4": "Nothing"} {
		dir := silo.addMovie(id, title).dir
		file := filepath.Join(dir, "theme.mp3")
		if id == "2" {
			file = filepath.Join(dir, "theme-music", "mine.flac")
		}
		if id == "4" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("user"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	p := &lookupProvider{fakeProvider: fakeProvider{selectErr: &provider.Error{Code: provider.Absent, Op: "themerrdb"}}}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(ctx, "sync", nil)
	if p.selects != 2 {
		t.Fatalf("%d lookups, want 2", p.selects)
	}
	got := map[string]string{}
	for _, row := range r.Rows {
		got[row.Item] = row.Action + ": " + row.Reason
		if row.Action == "preserved" && row.Destination != filepath.Join(silo.root, row.Item) {
			t.Fatalf("row %+v", row)
		}
	}
	for item, want := range map[string]string{
		"Theme file":   "preserved: existing root theme is preserved",
		"Theme folder": "preserved: unowned theme audio is preserved",
		"No lookup":    "source_unavailable: provider themerrdb: absent",
		"Nothing":      "source_unavailable: provider themerrdb: absent",
	} {
		if got[item] != want {
			t.Errorf("%s: %q, want %q", item, got[item], want)
		}
	}
	if !slices.Contains(r.Notices, "lookup status") || !slices.Equal(p.runs, []bool{true}) || !slices.Equal(p.ended, []bool{true}) {
		t.Fatalf("run hooks: %v %v %v", r.Notices, p.runs, p.ended)
	}
	s.Execute(ctx, "sync", map[string][]string{"lib": {"4"}})
	if !slices.Equal(p.runs, []bool{true, false}) {
		t.Fatalf("a run for new items counted as full: %v", p.runs)
	}
}

// A folder with a managed theme is still looked up when the user adds audio,
// so a changed source is reported as before.
func TestUserAudioBesideManagedThemeStillReportsChangedSource(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	dir := silo.addMovie("1", "Movie").dir
	p := &lookupProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 {
		t.Fatalf("first run: %+v", r)
	}
	if err := os.WriteFile(filepath.Join(dir, "theme.mp3"), []byte("user"), 0644); err != nil {
		t.Fatal(err)
	}
	p.candidates = []Candidate{{ID: "other", Title: "Other", Extension: "ogg"}}
	if r := s.Execute(ctx, "sync", nil); !hasAction(r.Rows, "selection_changed") {
		t.Fatalf("rows %+v", r.Rows)
	}
}

// A theme is recorded under the link that was current when it was downloaded,
// so later runs do not report a changed source.
func TestLinkIsConfirmedBeforeDownload(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("1", "Movie")
	p := &lookupProvider{fakeProvider: fakeProvider{staged: stagedAudio(t), candidates: []Candidate{{ID: "old", Title: "Movie", Extension: "ogg"}}}}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "preview", nil); p.confirms != 0 || !hasAction(r.Rows, "would_download") {
		t.Fatalf("a preview confirmed a link: %+v", r.Rows)
	}
	p.confirmErr = &provider.Error{Code: provider.Transient, Op: "themerrdb"}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 0 || p.calls.Load() != 0 || !hasAction(r.Rows, "source_unavailable") {
		t.Fatalf("unconfirmed link: %+v", r.Rows)
	}
	p.confirmErr, p.current = nil, &Candidate{ID: "new", Title: "Movie", Extension: "ogg"}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 || p.confirms != 2 {
		t.Fatalf("replaced link: %+v", r.Rows)
	}
	if records := s.general.engine.Records(); len(records) != 1 || records[0].SourceID != "new" {
		t.Fatalf("records %+v", records)
	}
	p.candidates = []Candidate{*p.current}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 0 || !hasAction(r.Rows, "discovered") || p.confirms != 2 {
		t.Fatalf("next run: %+v", r.Rows)
	}
}

// Only a run started from the page asks for the newest answers.
func TestRunFromThePageIsFresh(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("1", "Movie")
	p := &lookupProvider{fakeProvider: fakeProvider{staged: stagedAudio(t)}}
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	<-s.start("sync", nil, false).done
	r, err := s.Handle(ctx, &pluginv1.HandleHTTPRequest{Method: "POST", Path: "/run", Body: []byte("mode=sync")})
	if err != nil || r.GetStatusCode() != 303 {
		t.Fatal(r, err)
	}
	eventually(t, "the run did not end", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.jobs) == 0
	})
	if !slices.Equal(p.fresh, []bool{false, true}) {
		t.Fatalf("fresh runs: %v", p.fresh)
	}
}
