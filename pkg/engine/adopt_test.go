package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAdopt(t *testing.T) {
	ctx := context.Background()
	d, stage, stateDir := fixture(t)
	e, err := Open(stateDir, "general")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { e.Close() }()
	publish(t, e, d, stage)
	was := e.Records()[0]
	theme := Theme{Filename: was.Filename, SourceID: was.SourceID, Audio: was.Audio}
	if _, err := e.Adopt(ctx, d, []Theme{theme}); err == nil {
		t.Fatal("adopted a managed owner")
	}
	if err := e.forget(d); err != nil {
		t.Fatal(err)
	}
	if !e.Owns(d) {
		t.Fatal("marker not recognized")
	}
	other := d
	other.OwnerID = "item-2"
	if e.Owns(other) {
		t.Fatal("marker of another owner accepted")
	}
	if _, err := e.Adopt(ctx, other, []Theme{theme}); err == nil {
		t.Fatal("adopted for another owner")
	}
	// Every audio file in the folder must be accounted for.
	if _, err := e.Adopt(ctx, d, nil); err == nil {
		t.Fatal("adopted with unknown audio")
	}
	dir := filepath.Join(d.LocalPath, "theme-music")
	link := Theme{Filename: "general-id-link-title.mp3", SourceID: "link"}
	if err := os.Symlink(filepath.Join(dir, was.Filename), filepath.Join(dir, link.Filename)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Adopt(ctx, d, []Theme{theme, link}); err == nil {
		t.Fatal("adopted a symlink")
	}
	if err := os.Remove(filepath.Join(dir, link.Filename)); err != nil {
		t.Fatal(err)
	}
	if got := e.Records(); len(got) != 0 {
		t.Fatalf("a refusal left records: %+v", got)
	}

	if _, err := e.Adopt(ctx, d, []Theme{theme}); err != nil {
		t.Fatal(err)
	}
	e.Close()
	if e, err = Open(stateDir, "general"); err != nil {
		t.Fatal(err)
	}
	got := e.Records()
	if len(got) != 1 {
		t.Fatalf("not saved: %+v", got)
	}
	got[0].Updated = was.Updated
	if got[0] != was {
		t.Fatalf("record %+v, was %+v", got[0], was)
	}
	if left, err := e.Check(ctx, d); err != nil || len(left) != 1 {
		t.Fatalf("check=%+v err=%v", left, err)
	}
}
