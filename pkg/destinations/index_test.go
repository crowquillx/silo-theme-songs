package destinations

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// Resolve proves ownership, so an indexed inventory must give the same
// destinations and the same error as a scan of every file, whatever the
// library looks like: files of other items inside a folder, folder names that
// start alike, nested library roots, missing files and links.
func TestResolveSameWithIndex(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func(v ...string) string { return v[rng.Intn(len(v))] }
	accepted, refused := 0, map[string]bool{}
	base := t.TempDir()
	for round := range 100 {
		local := filepath.Join(base, fmt.Sprint(round))
		inv := siloapi.Inventory{Library: siloapi.Library{ID: "lib", Paths: []string{"/media"}}}
		if rng.Intn(4) == 0 {
			inv.Library.Paths = append(inv.Library.Paths, "/media/Show")
		}
		if rng.Intn(8) == 0 {
			inv.Library.Paths[0] = "/media/"
		}
		p := Policy{Mounts: []Mount{{"/media", local}}, AllowedRoots: []string{local}, FlatFallback: rng.Intn(2) == 0}
		seen := map[string]bool{}
		for n := range 1 + rng.Intn(6) {
			folder := pick("Show", "Show", "Show-2", "Show 2", "Film", "..Film")
			season := 1 + rng.Intn(2)
			rel := filepath.Join(folder, pick("", "Season 01", "Season 02", fmt.Sprintf("Season %02d", season)), fmt.Sprintf("e%d.mkv", n))
			if seen[rel] {
				continue
			}
			seen[rel] = true
			onDisk := filepath.Join(local, rel)
			if e := os.MkdirAll(filepath.Dir(onDisk), 0755); e != nil {
				t.Fatal(e)
			}
			switch rng.Intn(20) {
			case 0: // missing
			case 1:
				if e := os.Symlink("/nowhere", onDisk); e != nil {
					t.Fatal(e)
				}
			default:
				if e := os.WriteFile(onDisk, nil, 0644); e != nil {
					t.Fatal(e)
				}
			}
			if rng.Intn(20) == 0 {
				continue // unknown to Silo
			}
			item := folder
			if rng.Intn(12) == 0 {
				item = pick("Show", "Film", "Other")
			}
			path := "/media/" + rel
			if rng.Intn(25) == 0 {
				path = "/media/./" + rel
			}
			inv.Files = append(inv.Files, siloapi.Membership{File: siloapi.File{ID: fmt.Sprint("f", n), LibraryID: "lib", Path: path, ObservedRoot: "/media/" + folder}, ItemID: item, Season: season, Episode: n})
		}
		indexed := inv
		indexed.Index()
		for _, id := range []string{"Show", "Show-2", "Show 2", "Film", "..Film", "Other"} {
			for _, item := range []siloapi.Item{{ID: id, Type: "movie"}, {ID: id, Type: "series"}} {
				for _, season := range []*siloapi.Season{nil, {ID: "s1", Number: 1}, {ID: "s2", Number: 2}} {
					got, gotErr := p.Resolve(indexed, item, season)
					same := false
					// An item in several folders has them checked in random
					// order, so either of two errors can come first.
					for range 60 {
						want, wantErr := p.Resolve(inv, item, season)
						if same = slices.Equal(got, want) && fmt.Sprint(gotErr) == fmt.Sprint(wantErr); same {
							break
						}
					}
					if !same {
						want, wantErr := p.Resolve(inv, item, season)
						t.Fatalf("round %d, %s %s: indexed %+v, %v; scanned %+v, %v", round, item.Type, id, got, gotErr, want, wantErr)
					}
					if gotErr == nil {
						accepted++
					} else {
						refused[gotErr.Error()] = true
					}
				}
			}
		}
	}
	if accepted < 100 || !refused["owner directory contains another catalog item"] || !refused["unknown video beneath media owner"] || !refused["invalid server path"] {
		t.Fatalf("the libraries did not cover enough: %d accepted, refused %v", accepted, refused)
	}
}
