package pluginapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// A series folder that cannot be read for a moment has not changed owner, so
// its theme does not become stale. A folder that did change still does.
func TestUnreadableFolderDoesNotMakeThemeStale(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "series")
	item := silo.add("series:1", "series", "Show", fakeVideo{id: "e1", path: "Show/e1.mkv", season: 1, episode: 1})
	anime := &fakeProvider{staged: stagedAudio(t), claims: map[string]bool{"series:1": true}}
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	cfg.Policy = destinations.Policy{FlatFallback: true}
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 1 {
		t.Fatalf("%+v", r)
	}
	status := func() engine.Status { return s.anime.engine.Records()[0].Status }
	before := status()
	if rec := s.anime.engine.Records()[0]; !rec.Destination.Fallback {
		t.Fatalf("record=%+v", rec)
	}

	// The names of files in a folder this deep are too long for the system,
	// so looking them up fails, for root too.
	deep := filepath.Join(item.dir, "extras")
	for len(deep) < 4090 {
		deep = filepath.Join(deep, strings.Repeat("x", min(200, max(1, 4090-len(deep)-1))))
	}
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(ctx, "sync", nil)
	if got := status(); got != before || !hasAction(r.Rows, "deferred") || hasAction(r.Rows, "stale") || !strings.Contains(strings.Join(r.Errors, "\n"), "file name too long") {
		t.Errorf("status=%s, want %s; errors=%.300q", got, before, r.Errors)
	}
	if err := os.RemoveAll(filepath.Join(item.dir, "extras")); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); status() != before || len(r.Errors) != 0 {
		t.Errorf("after the folder is readable again: status=%s report=%+v", status(), r)
	}

	silo.write("Show/unknown.mkv")
	if r := s.Execute(ctx, "sync", nil); status() != engine.Stale || !hasAction(r.Rows, "stale") {
		t.Errorf("changed folder: status=%s report=%+v", status(), r)
	}
}
