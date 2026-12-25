package pluginapp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/crowquillx/silo-theme-songs/pkg/provider"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// readLibrary reads a whole library, from Silo's catalog listing when it can.
func (s *Server) readLibrary(r *run, lib siloapi.Library, progress func(done, total int)) (siloapi.Inventory, error) {
	if r.listing {
		inv, err := r.api.ListedInventory(r.ctx, lib, progress)
		if err == nil || r.ctx.Err() != nil {
			return inv, err
		}
		s.log.Info("catalog listing unavailable; reading each item instead", "library", lib.Name, "reason", err)
	}
	return r.api.InventoryProgress(r.ctx, lib, progress)
}

// processLibrary handles every item of a library. Items known only from Silo's
// catalog listing that need nothing are reported from it. All others are read
// in full first, so what follows is the same as without the listing.
func (s *Server) processLibrary(r *run, inv *siloapi.Inventory, general, anime *source) error {
	lib := inv.Library
	read := r.api.ReadListed(r.ctx, inv)
	listed := len(inv.Listed) > 0
	inv.Index()
	if anime != nil {
		s.planAnime(r, *inv, general, anime)
	}
	// Reading an item in full changes inv.Items.
	items := slices.Clone(inv.Items)
	if listed {
		position := make(map[string]int, len(items))
		for i, item := range items {
			position[item.ID] = i
		}
		defer func() {
			slices.SortFunc(inv.Unread, func(a, b siloapi.Unread) int { return position[a.ID] - position[b.ID] })
		}()
	}
	for i, item := range items {
		if r.ctx.Err() != nil {
			return nil
		}
		s.setProgress("%s: checking %s, %d of %d items, %d downloaded", taskName(r.mode), lib.Name, i, len(items), r.report.Downloaded)
		r.choices = nil
		if inv.Listed[item.ID] {
			// One item's choices serve both passes, so no source is asked twice.
			r.choices = map[string]choice{}
			if rows, ok := s.settled(r, *inv, item, general, anime); ok {
				for _, row := range rows {
					r.report.add(row)
				}
				continue
			}
			for _, v := range append(sharing(*inv, item), item) {
				if err := read(v); err != nil {
					return err
				}
			}
			// A read that found other files made a new list of them.
			inv.Reindex()
		}
		if listed {
			at := slices.IndexFunc(inv.Items, func(v siloapi.Item) bool { return v.ID == item.ID })
			if at < 0 {
				continue // unread
			}
			item = inv.Items[at]
			if r.animeTargets[item.ID] != nil {
				// They were planned from the listing, which has no season IDs.
				r.animeTargets[item.ID] = append([]Target{{Item: item}}, seasonTargets(*inv, item)...)
			}
		}
		s.processItem(r, *inv, item, general, anime)
	}
	return nil
}

// sharing returns the other listed items with a file in one of item's folders.
// Such a folder is refused for all of them, so each needs a full read anyway.
// Reading them together keeps the files of one that cannot be read out of the
// inventory, as in a run without the listing.
func sharing(inv siloapi.Inventory, item siloapi.Item) []siloapi.Item {
	var folders []string
	for _, f := range inv.ItemFiles(item.ID) {
		for _, root := range inv.Library.Paths {
			root = strings.TrimSuffix(root, "/") + "/"
			if rel, ok := strings.CutPrefix(f.Path, root); ok {
				if name, _, nested := strings.Cut(rel, "/"); nested && !slices.Contains(folders, root+name+"/") {
					folders = append(folders, root+name+"/")
				}
			}
		}
	}
	ids := map[string]bool{}
	for _, dir := range folders {
		for _, f := range inv.FilesWithin(dir) {
			if f.ItemID != item.ID && inv.Listed[f.ItemID] {
				ids[f.ItemID] = true
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var items []siloapi.Item
	for _, v := range inv.Items {
		if ids[v.ID] {
			items = append(items, v)
		}
	}
	return items
}

// settled returns the report rows of a listed item that needs no work: every
// theme is in place, or it has none. It changes nothing. ok is false when the
// item must be read in full.
func (s *Server) settled(r *run, inv siloapi.Inventory, item siloapi.Item, general, anime *source) (rows []Row, ok bool) {
	if r.skips(item) {
		return nil, true
	}
	try := *r
	try.preview, try.report = true, &Report{}
	s.processItem(&try, inv, item, general, anime)
	return try.report.Rows, len(try.report.Rows) > 0 && settledRows(try.report.Rows)
}

func settledRows(rows []Row) bool {
	for _, row := range rows {
		switch row.Action {
		case "discovered", "no_theme":
		case "preserved":
			if strings.HasPrefix(row.Reason, "cannot inspect") {
				return false
			}
		case "source_unavailable":
			// The source has no theme for the item, rather than failing.
			if !strings.HasSuffix(row.Reason, ": "+string(provider.Absent)) && !strings.HasSuffix(row.Reason, ": "+string(provider.MissingID)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// choice is a source's answer for an item.
type choice struct {
	candidates []Candidate
	claimed    bool
	err        error
}

// choose asks a source about targets, once per item for the same question.
func (r *run) choose(kind string, src *source, targets []Target, ask func() choice) choice {
	if r.choices == nil {
		return ask()
	}
	key := kind + " " + src.name
	for _, t := range targets {
		// Only what the sources use: the listing has no season IDs.
		item, season := t.Item, -1
		item.Versions, item.Themes = nil, nil
		if t.Season != nil {
			season = t.Season.Number
		}
		data, _ := json.Marshal([]any{item, season, t.Episodes, t.Paths})
		key += string(data)
	}
	c, ok := r.choices[key]
	if !ok {
		c = ask()
		r.choices[key] = c
	}
	return c
}

func (r *run) selectThemes(ctx context.Context, src *source, target Target) ([]Candidate, error) {
	c := r.choose("select", src, []Target{target}, func() choice {
		candidates, err := src.provider.Select(ctx, target)
		return choice{candidates: candidates, err: err}
	})
	return c.candidates, c.err
}

func (r *run) claims(src *source, claimer Claimer, targets []Target) (bool, error) {
	c := r.choose("claims", src, targets, func() choice {
		claimed, err := claimer.Claims(r.ctx, targets)
		return choice{claimed: claimed, err: err}
	})
	return c.claimed, c.err
}

// reportUnread reports the items a library read left out, before the rows and
// errors that follow the given positions.
func reportUnread(report *Report, inv siloapi.Inventory, row, problem int) {
	n := len(inv.Unread)
	if n == 0 {
		return
	}
	report.Partial = true
	report.Errors = slices.Insert(report.Errors, problem, fmt.Sprintf("Partial run: %d of %d items in library %s could not be read from Silo and were skipped. The next run tries them again.", n, n+len(inv.Items), inv.Library.Name))
	rows := make([]Row, 0, n)
	for _, u := range inv.Unread {
		rows = append(rows, unreadRow(u))
	}
	report.Rows = slices.Insert(report.Rows, row, rows...)
}
