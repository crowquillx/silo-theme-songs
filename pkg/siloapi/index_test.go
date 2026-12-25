package siloapi

import (
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The index must answer exactly as a scan of Files with filepath.Rel does.
func TestIndexMatchesScan(t *testing.T) {
	within := func(root, path string) bool {
		r, e := filepath.Rel(root, path)
		return e == nil && r != ".." && !strings.HasPrefix(r, "../") && !filepath.IsAbs(r)
	}
	parts := []string{"a", "a b", "a-", "a.", "..a", "A", "b", ".", "..", "", "é", "a\xff"}
	rng := rand.New(rand.NewSource(1))
	path := func() string {
		p := ""
		for range 1 + rng.Intn(4) {
			p += "/" + parts[rng.Intn(len(parts))]
		}
		return p
	}
	found := 0
	for range 3000 {
		inv := Inventory{}
		for range rng.Intn(30) {
			p := path()
			if rng.Intn(20) == 0 {
				p = strings.TrimPrefix(p, "/")
			}
			inv.Files = append(inv.Files, Membership{File: File{Path: p}, ItemID: string(rune('a' + rng.Intn(4)))})
		}
		plain := inv
		inv.Index()
		root := path()
		var inside, item []Membership
		for _, f := range inv.Files {
			if within(root, f.Path) {
				inside = append(inside, f)
			}
			if f.ItemID == "b" {
				item = append(item, f)
			}
		}
		found += len(inside)
		for _, v := range []*Inventory{&plain, &inv} {
			if got := v.FilesWithin(root); !slices.Equal(got, inside) {
				t.Fatalf("root %q: got %v want %v", root, got, inside)
			}
			if got := v.ItemFiles("b"); !slices.Equal(got, item) {
				t.Fatalf("got %v want %v", got, item)
			}
		}
	}
	if found == 0 {
		t.Fatal("no file was ever inside a folder")
	}
}

// An inventory given other files must not answer from the old ones.
func TestIndexIgnoredForOtherFiles(t *testing.T) {
	file := func(item string) Membership {
		return Membership{File: File{Path: "/" + item + "/f"}, ItemID: item}
	}
	old := []Membership{file("a"), file("b")}
	for name, files := range map[string][]Membership{
		"same length": {file("a"), file("z")},
		"longer":      append(old[:2:2], file("z")),
		"appended":    append(slices.Grow(slices.Clone(old), 5), file("z")),
		"shorter":     {file("z")},
		"cut":         old[1:],
		"none":        nil,
	} {
		inv := Inventory{Files: old}
		inv.Index()
		inv.Files = files
		for _, item := range []string{"a", "b", "z"} {
			want := 0
			for _, f := range files {
				if f.ItemID == item {
					want++
				}
			}
			if got := inv.ItemFiles(item); len(got) != want {
				t.Errorf("%s: files of %s: %v", name, item, got)
			}
			if got := inv.FilesWithin("/" + item); len(got) != want {
				t.Errorf("%s: files within /%s: %v", name, item, got)
			}
		}
	}
	// Files read into an empty inventory after it was indexed.
	inv := Inventory{}
	inv.Index()
	inv.Files = old
	if len(inv.ItemFiles("a")) != 1 || len(inv.FilesWithin("/b")) != 1 {
		t.Error("files added to an empty inventory were not found")
	}
}
