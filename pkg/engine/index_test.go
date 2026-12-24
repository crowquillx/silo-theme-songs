package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// checkIndex compares every indexed lookup with a scan of all records. It
// leaves the indexes built, so the next change has to clear them.
func checkIndex(t *testing.T, e *Engine, paths, items []string) {
	t.Helper()
	records := e.Records()
	for _, path := range paths {
		var want []Record
		for i, r := range records {
			if r.LocalPath == path {
				want = append(want, r)
				if got := e.find(r); got != i {
					t.Errorf("find %s in %s: %d, want %d", r.Filename, path, got, i)
				}
			}
		}
		if got := e.RecordsAt(path); !slices.Equal(got, want) {
			t.Errorf("records at %s: %+v, want %+v", path, got, want)
		}
	}
	for _, item := range items {
		want := slices.ContainsFunc(records, func(r Record) bool { return r.Destination.ItemID == item && r.Status != Failed })
		if e.Manages(item) != want {
			t.Errorf("manages %s: want %v", item, want)
		}
	}
}

func TestIndexFollowsRecords(t *testing.T) {
	ctx := context.Background()
	a, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { e.Close() }()
	folder := func(name string) destinations.Destination {
		d := a
		d.LocalPath = filepath.Join(filepath.Dir(a.LocalPath), name)
		d.ItemID, d.OwnerID = name, name
		if err := os.MkdirAll(d.LocalPath, 0755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	b, c := folder("b"), folder("c")
	paths, items := []string{a.LocalPath, b.LocalPath, c.LocalPath, "/none"}, []string{"item", "b", "c", "moved", "none"}
	check := func(step string, records int) {
		t.Helper()
		if len(e.Records()) != records {
			t.Fatalf("%s: %d records, want %d", step, len(e.Records()), records)
		}
		checkIndex(t, e, paths, items)
		if t.Failed() {
			t.Fatalf("after %s", step)
		}
	}
	// failSave makes the engine unable to write its state while f runs.
	failSave := func(f func() error) {
		t.Helper()
		root := e.root
		broken, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		broken.Close()
		e.root = broken
		err = f()
		e.root = root
		if err == nil {
			t.Fatal("a failed save was not reported")
		}
	}
	publishTo := func(d destinations.Destination) error {
		_, err := e.Publish(ctx, d, "tmdb:123", "general-themerrdb-123-title.mp3", stage, func(context.Context) error { return nil })
		return err
	}

	check("open", 0)
	ra := publish(t, e, a, stage)
	check("first publish", 1)
	rb := publish(t, e, b, stage)
	check("second publish", 2)
	failSave(func() error { return publishTo(c) })
	check("publish that could not be saved", 2)
	publish(t, e, c, stage)
	check("third publish", 3)

	// A failed record is replaced in place, here for another item.
	e.state.Records[1].Status = Failed
	check("failure", 3)
	moved := b
	moved.ItemID = "moved"
	failSave(func() error { return publishTo(moved) })
	check("replacement that could not be saved", 3)
	if e.Manages("moved") {
		t.Fatal("a rolled back replacement is still managed")
	}
	if err := os.Remove(filepath.Join(b.LocalPath, "theme-music", rb.Filename)); err != nil {
		t.Fatal(err)
	}
	rb = publish(t, e, moved, stage)
	check("replacement", 3)
	if !e.Manages("moved") || e.Manages("b") {
		t.Fatal("the replaced record's item was kept")
	}

	failSave(func() error { return e.Remove(ctx, ra) })
	check("removal that could not be saved", 3)
	e.mu.Lock()
	failSave(func() error { return e.drop(0) })
	e.mu.Unlock()
	check("drop that could not be saved", 3)
	if err := e.Remove(ctx, ra); err != nil {
		t.Fatal(err)
	}
	check("removal", 2)
	e.mu.Lock()
	err = e.drop(0)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	check("drop", 1)

	if _, err := e.MarkAttempt(c, rb.Filename, false); err != nil {
		t.Fatal(err)
	}
	if err := e.MarkStale(c); err != nil {
		t.Fatal(err)
	}
	check("status changes", 1)

	// An interrupted removal finishes, and a reopened state is indexed anew.
	e.state.Records[0].Status = Removing
	if _, err := e.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	check("recovered removal", 0)
	publish(t, e, a, stage)
	e.Close()
	if e, err = Open(stateDir, "general"); err != nil {
		t.Fatal(err)
	}
	check("reopen", 1)
}
