package siloapi

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
)

// Scans counts the lookups that had to scan all of an inventory's files.
// Tests use it to check that a run indexes a library before looking files up.
var Scans atomic.Int64

// fileIndex finds an inventory's files by item and by folder.
type fileIndex struct {
	files  []Membership // the Files it was built from
	byItem map[string][]int
	paths  []indexedPath // sorted by path
}

type indexedPath struct {
	path string // cleaned
	i    int    // position in files
}

// Index makes ItemFiles and FilesWithin look files up instead of scanning
// them all. Call it once Files is complete, and do not change the item or path
// of its elements afterwards. An inventory given another Files slice scans that
// one until Reindex.
func (inv *Inventory) Index() {
	x := &fileIndex{files: inv.Files, byItem: map[string][]int{}, paths: make([]indexedPath, len(inv.Files))}
	for i := range inv.Files {
		f := &inv.Files[i]
		x.byItem[f.ItemID] = append(x.byItem[f.ItemID], i)
		x.paths[i] = indexedPath{filepath.Clean(f.Path), i}
	}
	slices.SortFunc(x.paths, func(a, b indexedPath) int { return strings.Compare(a.path, b.path) })
	inv.index = x
}

// Reindex indexes the files again if they are not the ones of the index.
func (inv *Inventory) Reindex() {
	if !inv.indexed() {
		inv.Index()
	}
}

// indexed reports whether the index was built from the current Files.
func (inv *Inventory) indexed() bool {
	x := inv.index
	return x != nil && len(x.files) == len(inv.Files) && (len(inv.Files) == 0 || &x.files[0] == &inv.Files[0])
}

func (inv *Inventory) pick(at []int) []Membership {
	out := make([]Membership, len(at))
	for n, i := range at {
		out[n] = inv.Files[i]
	}
	return out
}

// ItemFiles returns an item's files, in the order of Files.
func (inv *Inventory) ItemFiles(id string) []Membership {
	if inv.indexed() {
		return inv.pick(inv.index.byItem[id])
	}
	Scans.Add(1)
	var out []Membership
	for _, f := range inv.Files {
		if f.ItemID == id {
			out = append(out, f)
		}
	}
	return out
}

// FilesWithin returns every item's files at or below an absolute folder, in
// the order of Files.
func (inv *Inventory) FilesWithin(folder string) []Membership {
	if !inv.indexed() {
		Scans.Add(1)
		var out []Membership
		for _, f := range inv.Files {
			if r, e := filepath.Rel(folder, f.Path); e == nil && r != ".." && !strings.HasPrefix(r, "../") {
				out = append(out, f)
			}
		}
		return out
	}
	folder = filepath.Clean(folder)
	below := strings.TrimSuffix(folder, "/") + "/"
	// The paths with one prefix are next to each other. A sibling such as
	// "Show-2" can sort between "Show" and "Show/", so look those up apart.
	var at []int
	collect := func(from string, match func(string) bool) {
		paths := inv.index.paths
		for i := sort.Search(len(paths), func(i int) bool { return paths[i].path >= from }); i < len(paths) && match(paths[i].path); i++ {
			at = append(at, paths[i].i)
		}
	}
	if folder != below {
		collect(folder, func(p string) bool { return p == folder })
	}
	collect(below, func(p string) bool { return strings.HasPrefix(p, below) })
	slices.Sort(at)
	return inv.pick(at)
}
