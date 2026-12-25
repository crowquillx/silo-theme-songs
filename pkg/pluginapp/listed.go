package pluginapp

import (
	"hash/crc32"
	"slices"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// clean remembers a full read of an item that found nothing wrong with it.
// While Silo's catalog listing shows the item as it was, runs do not read it
// again unless it needs something.
type clean struct {
	// Digest is siloapi's digest of the item.
	Digest string `json:"d"`
	// Read is when the item was read in full, in Unix seconds.
	Read int64 `json:"r"`
	// Missing holds the paths of files that Silo keeps for the item but does
	// not list. Should one be back on disk, the item is refused.
	Missing []string `json:"m,omitempty"`
}

// rereadItems is how often an item is read in full whatever the listing says,
// for changes that it does not show. The day depends on the item's ID, so that
// a thirtieth of a library is due each day.
const rereadItems = 30 * 24 * 60 * 60

func (c clean) due(id string, now time.Time) bool {
	shift := int64(crc32.ChecksumIEEE([]byte(id)) % rereadItems)
	return (c.Read+shift)/rereadItems != (now.Unix()+shift)/rereadItems
}

// readLibrary reads a whole library. Items in known that need nothing and that
// Silo's catalog listing shows unchanged are not read: their report rows are
// in kept. All others are read in full before any item is handled.
//
// Finding out what needs nothing takes the records as they are after
// maintain, so that has run when kept is not nil.
func (s *Server) readLibrary(r *run, lib siloapi.Library, sources []*source, known map[string]clean, progress func(done, total int)) (inv siloapi.Inventory, kept map[string][]Row, err error) {
	if len(known) == 0 || !r.canList(s) {
		inv, err = r.api.InventoryProgress(r.ctx, lib, progress)
		return inv, nil, err
	}
	items, err := r.api.Catalog(r.ctx, lib)
	if err != nil {
		return siloapi.Inventory{Library: lib}, nil, err
	}
	inv, err = r.api.ListFiles(r.ctx, lib, items)
	if err != nil {
		// Without the listing nothing is kept.
		s.log.Info("catalog listing unavailable; reading each item instead", "library", lib.Name, "reason", err)
	} else {
		if !r.preview {
			for _, src := range sources {
				s.maintain(r, src, lib)
			}
		}
		kept = s.unchanged(r, &inv, sources, known)
	}
	inv, err = r.api.ReadItems(r.ctx, items, inv, func(id string) bool { _, ok := kept[id]; return ok }, progress)
	return inv, kept, err
}

// canList reports whether runs may rely on Silo's catalog listing. It asks
// Silo once per run.
func (r *run) canList(s *Server) bool {
	if r.listing == nil {
		// Files above a quality limit are listed, but not in full reads.
		ok := !r.limited
		if ok {
			if err := r.api.CanList(r.ctx); err != nil {
				s.log.Info("not using Silo's catalog listing; reading each item instead", "reason", err)
				ok = false
			}
		}
		r.listing = &ok
	}
	return *r.listing
}

// unchanged returns the report rows of the listed items that are as known says
// and need nothing. It handles each as a preview, which changes nothing.
func (s *Server) unchanged(r *run, inv *siloapi.Inventory, sources []*source, known map[string]clean) map[string][]Row {
	general, anime := splitSources(sources)
	inv.Index()
	if anime != nil {
		s.planAnime(r, *inv, general, anime)
	}
	now := time.Now()
	kept := map[string][]Row{}
	for i, item := range inv.Items {
		if r.ctx.Err() != nil {
			break
		}
		c := known[item.ID]
		if c.Digest == "" || c.Digest != inv.Digest(item) || c.due(item.ID, now) {
			continue
		}
		s.setProgress("%s: checking %s, %d of %d items", taskName(r.mode), inv.Library.Name, i, len(inv.Items))
		for _, path := range c.Missing {
			inv.Unmatched[item.ID] = append(inv.Unmatched[item.ID], siloapi.File{Path: path})
		}
		try := *r
		try.preview, try.report, try.returned = true, &Report{}, nil
		s.processItem(&try, *inv, item, general, anime)
		if !slices.ContainsFunc(try.report.Rows, needsRead) && len(try.report.Errors) == 0 {
			kept[item.ID] = try.report.Rows
		}
	}
	return kept
}

// needsRead reports whether a row found for an item from the listing is only
// certain, or can only be acted on, after a full read.
func needsRead(row Row) bool {
	switch row.Action {
	case "discovered", "preserved", "no_theme", "source_unavailable", "needs_review", "selection_changed", "destination_unconfirmed":
		return false
	}
	return true
}

// remember returns what to keep of a full read of an item whose rows are
// given, or false when the next run must read it again.
func remember(inv *siloapi.Inventory, item siloapi.Item, rows []Row) (clean, bool) {
	refused := slices.ContainsFunc(rows, func(row Row) bool { return row.Action == "refused" || row.Action == "deferred" })
	c := clean{Digest: inv.Digest(item), Read: time.Now().Unix()}
	for _, f := range inv.Unmatched[item.ID] {
		c.Missing = append(c.Missing, f.Path)
	}
	return c, c.Digest != "" && !refused
}

func splitSources(sources []*source) (general, anime *source) {
	if len(sources) > 1 {
		anime = sources[1]
	}
	return sources[0], anime
}
