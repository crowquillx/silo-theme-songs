package siloapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// CanList returns nil when ListFiles agrees with reading each item: this
// Silo lists its catalog with file paths, and the API key's account has no
// playback quality limit. The listing also has the files above such a limit,
// which the other reads leave out.
func (c *Client) CanList(ctx context.Context) error {
	var can struct {
		FilePaths bool `json:"item_file_paths"`
	}
	if e := c.get(ctx, "/admin/catalog/capabilities", nil, &can); e != nil {
		return e
	}
	if !can.FilePaths {
		return ErrNoListing
	}
	limit, e := c.accountQuality(ctx)
	if e != nil {
		return e
	}
	if limit != "" {
		return errors.New("the API key's account has a playback quality limit")
	}
	return nil
}

// ListFiles reads the files of a library's items through Silo's administrator
// listing, 200 movies, series and episodes at a time. Check CanList first.
//
// The listing leaves out what the ownership checks need: each file's observed
// root, season IDs, and rows Silo keeps for missing files. It serves to see
// that an item is as it was when it was last read; see Digest. An item it
// contradicts itself about has a refusal, and one it lacks has no files.
func (c *Client) ListFiles(ctx context.Context, lib Library, items []Item) (Inventory, error) {
	inv := newInventory(lib)
	rows, e := pages[listedItem](ctx, c, "/admin/catalog/items", url.Values{"library_id": {lib.ID}, "include_file_paths": {"true"}, "limit": {"200"}}, true)
	if e != nil {
		return inv, e
	}
	kinds := map[string]string{}
	for _, item := range items {
		kinds[item.ID] = item.Type
	}
	files := map[string][]Membership{}
	owners := map[string]string{} // by file ID
	last := ""
	refuse := func(id string) { inv.Refusals[id] = "Silo's catalog listing is inconsistent for this item" }
	for _, row := range rows {
		// Rows come in content ID order, so this also finds repeats.
		if row.ID <= last {
			return inv, errors.New("Silo's catalog listing is out of order")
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
	for _, item := range items {
		inv.Items = append(inv.Items, item)
		inv.Listed[item.ID] = true
		inv.Files = append(inv.Files, files[item.ID]...)
		if item.Type == "series" {
			var numbers []int
			for _, f := range files[item.ID] {
				numbers = append(numbers, f.Season)
			}
			slices.Sort(numbers)
			for _, n := range slices.Compact(numbers) {
				inv.Seasons[item.ID] = append(inv.Seasons[item.ID], Season{Number: n})
			}
		}
	}
	return inv, nil
}

// take copies an item from a listing.
func (inv *Inventory) take(listed Inventory, item Item) {
	inv.Items = append(inv.Items, item)
	inv.Files = append(inv.Files, listed.ItemFiles(item.ID)...)
	inv.Listed[item.ID] = true
	if v, ok := listed.Seasons[item.ID]; ok {
		inv.Seasons[item.ID] = v
	}
	if v, ok := listed.Unmatched[item.ID]; ok {
		inv.Unmatched[item.ID] = v
	}
}

// Digest identifies what both a listing and a full read say about an item. It
// is empty when either says something is wrong with it.
func (inv *Inventory) Digest(item Item) string {
	if inv.Refusals[item.ID] != "" {
		return ""
	}
	item.Versions, item.Themes = nil, nil
	files := inv.ItemFiles(item.ID)
	var parts []string
	for _, f := range files {
		// Which folder is the item's own depends on the library's folders.
		if !slices.ContainsFunc(inv.Library.Paths, func(root string) bool {
			return below(root, f.ObservedRoot) && (f.ObservedRoot == f.Path || below(f.ObservedRoot, f.Path))
		}) {
			return "" // the listing would not show why this item is refused
		}
		parts = append(parts, fmt.Sprintf("%q %q %d %d", f.ID, f.Path, f.Season, f.Episode))
	}
	slices.Sort(parts)
	data, _ := json.Marshal([]any{inv.Library.Paths, item, parts})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// below reports whether an absolute path is inside a folder.
func below(folder, path string) bool {
	return strings.HasPrefix(path, strings.TrimSuffix(folder, "/")+"/")
}
