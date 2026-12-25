package engine

import (
	"os"
	"slices"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// OwnerMarker is the file that names the owner of a folder with themes.
const OwnerMarker = ownerMarker

// forgotten is what stays of a theme whose folder was deleted. Should the
// folder come back, at this or another path, it tells whether the file is
// still the one that was saved, so an edited theme stays protected.
type forgotten struct {
	OwnerID   string `json:"owner_id"`
	Filename  string `json:"filename"`
	Checksum  string `json:"checksum"`
	Size      int64  `json:"size"`
	Protected bool   `json:"protected,omitempty"`
}

// rememberForgotten notes the themes of records about to be dropped. The
// oldest notes go when there are too many. The caller holds e.mu.
func (e *Engine) rememberForgotten(records []Record) {
	notes := slices.Clone(e.state.Forgotten)
	for _, r := range records {
		if r.Status == Failed {
			continue
		}
		notes = slices.DeleteFunc(notes, func(f forgotten) bool { return f.OwnerID == r.OwnerID && f.Filename == r.Filename })
		notes = append(notes, forgotten{r.OwnerID, r.Filename, r.Checksum, r.Size, r.Status == Protected})
	}
	if extra := len(notes) - maxRecords; extra > 0 {
		notes = notes[extra:]
	}
	e.state.Forgotten = notes
}

// edited reports whether a returned theme was protected before its record was
// forgotten, or differs from it. The caller holds e.mu.
func (e *Engine) edited(ownerID, filename, checksum string, size int64) bool {
	return slices.ContainsFunc(e.state.Forgotten, func(f forgotten) bool {
		return f.OwnerID == ownerID && f.Filename == filename && (f.Protected || f.Checksum != checksum || f.Size != size)
	})
}

// Edited reports whether Adopt would protect a theme file. A file that cannot
// be read counts as edited.
func (e *Engine) Edited(dest destinations.Destination, filename string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.ContainsFunc(e.state.Forgotten, func(f forgotten) bool { return f.OwnerID == dest.OwnerID && f.Filename == filename }) {
		return false
	}
	owner, err := os.OpenRoot(dest.LocalPath)
	if err != nil {
		return true
	}
	defer owner.Close()
	theme, err := owner.OpenRoot("theme-music")
	if err != nil {
		return true
	}
	defer theme.Close()
	checksum, size, err := checksumTheme(theme, filename)
	return err != nil || e.edited(dest.OwnerID, filename, checksum, size)
}
