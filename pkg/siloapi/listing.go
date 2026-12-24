package siloapi

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
)

// ErrNoListing means this Silo does not list its catalog with file paths for
// this API key, because it predates the listing or the key may not read paths.
var ErrNoListing = errors.New("Silo does not offer its catalog listing with file paths to this API key")

// listedItem is a movie, series or episode in Silo's administrator listing.
type listedItem struct {
	ID       string `json:"content_id"`
	Type     string `json:"type"`
	SeriesID string `json:"series_id"`
	Season   *int   `json:"season_number"`
	Episode  *int   `json:"episode_number"`
	Versions []struct {
		FileID    string `json:"file_id"`
		LibraryID string `json:"library_id"`
		Path      string `json:"file_path"`
	} `json:"versions"`
}

// ListedInventory reads a library through Silo's administrator listing, 200
// movies, series and episodes at a time, instead of several requests an item.
// Its items are the ones /catalog shows the profile, in title order.
//
// The listing leaves out what the ownership checks need: each file's observed
// root, season IDs, and rows Silo keeps for missing files. All items are
// therefore in Listed. That is enough to see that an item needs nothing;
// anything else needs ReadListed first. An item the listing contradicts itself
// about has a refusal, and one it lacks has no files.
//
// The caller reads the library with InventoryProgress after any error.
func (c *Client) ListedInventory(ctx context.Context, lib Library, progress func(done, total int)) (Inventory, error) {
	inv := newInventory(lib)
	if !Eligible(lib) {
		return inv, errors.New("unsupported library kind")
	}
	var can struct {
		FilePaths bool `json:"item_file_paths"`
	}
	if e := c.get(ctx, "/admin/catalog/capabilities", nil, &can); e != nil {
		return inv, e
	}
	if !can.FilePaths {
		return inv, ErrNoListing
	}
	rows, e := pages[Item](ctx, c, "/catalog", url.Values{"library_id": {lib.ID}, "sort": {"title"}}, true)
	if e != nil {
		return inv, e
	}
	kinds := map[string]string{}
	for _, row := range rows {
		if row.Type != "movie" && row.Type != "series" {
			continue
		}
		if kinds[row.ID] != "" {
			return inv, errors.New("duplicate catalog item")
		}
		kinds[row.ID] = row.Type
		inv.Items = append(inv.Items, row)
		inv.Listed[row.ID] = true
	}

	files := map[string][]Membership{}
	owners := map[string]string{} // by file ID
	last, done := "", 0
	refuse := func(id string) { inv.Refusals[id] = "Silo's catalog listing is inconsistent for this item" }
	q := url.Values{"library_id": {lib.ID}, "include_file_paths": {"true"}, "limit": {"200"}}
	e = eachPage(ctx, c, "/admin/catalog/items", q, true, func(page []listedItem) error {
		for _, row := range page {
			// Rows come in content ID order, so this also finds repeats.
			if row.ID <= last {
				return errors.New("Silo's catalog listing is out of order")
			}
			last = row.ID
			m := Membership{ItemID: row.ID, Kind: row.Type, Season: -1}
			if row.Type == "episode" {
				m = Membership{ItemID: row.SeriesID, Kind: "series"}
			}
			kind := kinds[m.ItemID]
			if kind == "" {
				continue // hidden from the profile
			}
			if row.Type != "episode" {
				done++
			}
			if kind != m.Kind || row.Type == "episode" && (row.Season == nil || row.Episode == nil) {
				refuse(m.ItemID)
				continue
			}
			if row.Type == "episode" {
				m.Season, m.Episode = *row.Season, *row.Episode
			}
			for _, v := range row.Versions {
				if v.LibraryID != lib.ID {
					continue
				}
				// A file moved to another item between two pages is listed twice.
				if owner, ok := owners[v.FileID]; ok {
					refuse(owner)
					refuse(m.ItemID)
					continue
				}
				owners[v.FileID] = m.ItemID
				if !filepath.IsAbs(v.Path) || strings.Contains(v.Path, "\x00") {
					refuse(m.ItemID)
					continue
				}
				// Silo itself reports a file's folder where it stored no observed root.
				m.File = File{ID: v.FileID, LibraryID: v.LibraryID, Path: v.Path, ObservedRoot: filepath.Dir(v.Path)}
				files[m.ItemID] = append(files[m.ItemID], m)
			}
		}
		if progress != nil {
			progress(done, len(inv.Items))
		}
		return nil
	})
	if e != nil {
		return inv, e
	}
	for _, item := range inv.Items {
		own := files[item.ID]
		// The order of the item's own file list: by numeric ID.
		slices.SortFunc(own, func(a, b Membership) int {
			return cmp.Or(len(a.ID)-len(b.ID), strings.Compare(a.ID, b.ID))
		})
		inv.Files = append(inv.Files, own...)
		if item.Type != "series" {
			continue
		}
		var seasons []Season
		for _, f := range own {
			if !slices.ContainsFunc(seasons, func(s Season) bool { return s.Number == f.Season }) {
				seasons = append(seasons, Season{Number: f.Season})
			}
		}
		slices.SortFunc(seasons, func(a, b Season) int { return a.Number - b.Number })
		inv.Seasons[item.ID] = seasons
	}
	return inv, nil
}

// ReadListed returns a function that reads one item of a listed inventory in
// full and replaces what the listing said about it. Failures are handled as in
// InventoryProgress: an item that fails for a transient reason moves to
// Unread, and an error ends the library read.
func (c *Client) ReadListed(ctx context.Context, inv *Inventory) func(Item) error {
	full := newInventory(inv.Library)
	read := c.itemReader(ctx, &full)
	return func(item Item) error {
		full.Items, full.Files, full.Unread = nil, nil, nil
		if e := read(item.ID, item.Title); e != nil {
			return e
		}
		inv.replace(item.ID, full)
		return nil
	}
}

// replace takes an item from a full read of it, or drops it if it is unread.
func (inv *Inventory) replace(id string, full Inventory) {
	delete(inv.Listed, id)
	delete(inv.Seasons, id)
	delete(inv.Refusals, id)
	inv.Unread = append(inv.Unread, full.Unread...)
	if len(full.Items) == 0 {
		inv.Items = without(inv.Items, func(v Item) bool { return v.ID == id })
	} else {
		if i := slices.IndexFunc(inv.Items, func(v Item) bool { return v.ID == id }); i >= 0 {
			inv.Items[i] = full.Items[0]
		}
		if v, ok := full.Seasons[id]; ok {
			inv.Seasons[id] = v
		}
		if v, ok := full.Refusals[id]; ok {
			inv.Refusals[id] = v
		}
		if v, ok := full.Unmatched[id]; ok {
			inv.Unmatched[id] = v
		}
	}
	// Files keep their places when they are the same ones, as they mostly are.
	// Otherwise Files is a new slice, never a reordered one.
	var at []int
	for i := range inv.Files {
		if inv.Files[i].ItemID == id {
			at = append(at, i)
		}
	}
	same := len(at) == len(full.Files)
	for n := 0; same && n < len(at); n++ {
		old := inv.Files[at[n]]
		same = old.ID == full.Files[n].ID && old.Path == full.Files[n].Path
	}
	if !same {
		inv.Files = append(without(inv.Files, func(f Membership) bool { return f.ItemID == id }), full.Files...)
		return
	}
	for n, i := range at {
		inv.Files[i] = full.Files[n]
	}
}

// without returns a new slice of the elements drop does not report.
func without[T any](in []T, drop func(T) bool) []T {
	out := make([]T, 0, len(in))
	for _, v := range in {
		if !drop(v) {
			out = append(out, v)
		}
	}
	return out
}
