package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// Theme describes a saved theme file that has no record.
type Theme struct {
	Filename, SourceID, Audio string
}

// Owns reports whether an owner's folder holds this provider's marker for it.
func (e *Engine) Owns(dest destinations.Destination) bool {
	owner, err := os.OpenRoot(dest.LocalPath)
	if err != nil {
		return false
	}
	defer owner.Close()
	return requireMarkerAt(owner, e.provider, dest.OwnerID) == nil
}

// Adopt records themes this provider saved for an owner whose records are
// gone, such as those of a folder that was missing for a while. The marker
// must name the owner, and themes must cover all audio in the folder. The
// A file that was edited, as far as the engine still knows, becomes protected.
// Without a note of it, such as after the state was lost, it is taken as it is.
func (e *Engine) Adopt(ctx context.Context, dest destinations.Destination, themes []Theme) ([]Record, error) {
	if err := validDestination(dest); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errors.New("engine closed")
	}
	owner, unlock, err := lockOwner(ctx, dest.LocalPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := requireMarker(owner, e.provider, dest.OwnerID); err != nil {
		return nil, err
	}
	for _, i := range e.at(dest.LocalPath) {
		if e.state.Records[i].Status != Failed {
			return nil, errors.New("owner already has managed themes")
		}
	}
	theme, err := themeRoot(owner)
	if err != nil {
		return nil, err
	}
	defer theme.Close()
	var adopted []Record
	owned := map[string]Record{}
	for _, t := range themes {
		if !validFilename(t.Filename) || !sourcePattern.MatchString(t.SourceID) || !audioPattern.MatchString(t.Audio) {
			return nil, errors.New("invalid theme")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		checksum, size, err := checksumTheme(theme, t.Filename)
		if err != nil {
			return nil, err
		}
		r := Record{Destination: dest, Provider: e.provider, LibraryID: dest.LibraryID, OwnerID: dest.OwnerID, LocalPath: dest.LocalPath, ServerPath: dest.ServerPath, Fingerprint: dest.Fingerprint, SourceID: t.SourceID, Audio: t.Audio, Filename: t.Filename, Checksum: checksum, Size: size, Status: Published, Updated: time.Now().UTC()}
		if e.edited(dest.OwnerID, t.Filename, checksum, size) {
			r.Status = Protected
		}
		owned[t.Filename] = r
		adopted = append(adopted, r)
	}
	if err := checkUnownedAudio(owner, theme, owned); err != nil {
		return nil, err
	}
	old, notes := e.state.Records, e.state.Forgotten
	// Only failed records can be left for this folder.
	records := slices.DeleteFunc(slices.Clone(old), func(r Record) bool { return r.LocalPath == dest.LocalPath })
	if len(records)+len(adopted) > maxRecords {
		return nil, errors.New("engine state full")
	}
	e.state.Records = append(records, adopted...)
	e.state.Forgotten = slices.DeleteFunc(slices.Clone(notes), func(f forgotten) bool {
		_, ok := owned[f.Filename]
		return ok && f.OwnerID == dest.OwnerID
	})
	e.reindex()
	if err := e.save(); err != nil {
		e.state.Records, e.state.Forgotten = old, notes
		e.reindex()
		return nil, err
	}
	return adopted, nil
}

func checksumTheme(theme *os.Root, filename string) (string, int64, error) {
	info, err := theme.Lstat(filename)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxAudioBytes {
		return "", 0, fmt.Errorf("not a theme file: %s", filename)
	}
	f, err := theme.Open(filename)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return checksumReader(f)
}
