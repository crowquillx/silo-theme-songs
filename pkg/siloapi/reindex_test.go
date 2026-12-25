package siloapi

import (
	"slices"
	"testing"
)

// An item read in full may have other files than the listing said. The index
// must follow, or a folder could look like it belongs to one item only.
func TestReindexAfterChangedItem(t *testing.T) {
	file := func(item, id, path string) Membership {
		return Membership{File: File{ID: id, LibraryID: "lib", Path: path}, ItemID: item, Kind: "movie", Season: -1}
	}
	inv := newInventory(Library{ID: "lib", Type: "movies"})
	inv.Items = []Item{{ID: "a"}, {ID: "b"}}
	inv.Files = []Membership{file("a", "1", "/m/A/a.mkv"), file("b", "2", "/m/B/b.mkv")}
	inv.Index()
	full := newInventory(inv.Library)
	full.Items = []Item{{ID: "b"}}
	full.Files = []Membership{file("b", "2", "/m/B/b.mkv"), file("b", "3", "/m/A/extra.mkv")}
	inv.replace("b", full)
	inv.Reindex()
	before := Scans.Load()
	if got := inv.FilesWithin("/m/A"); len(got) != 2 {
		t.Fatalf("files in A: %+v", got)
	}
	if got := inv.ItemFiles("b"); len(got) != 2 {
		t.Fatalf("files of b: %+v", got)
	}
	inv.replace("b", newInventory(inv.Library))
	inv.Reindex()
	if got := inv.FilesWithin("/m"); len(got) != 1 || slices.ContainsFunc(got, func(f Membership) bool { return f.ItemID == "b" }) {
		t.Fatalf("files after b left: %+v", got)
	}
	if n := Scans.Load() - before; n != 0 {
		t.Fatalf("%d lookups scanned every file", n)
	}
}
