package pluginapp

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/engine"
)

// savedName matches what follows the source's name in the names filename
// gives to published themes, which are always MP3.
var savedName = regexp.MustCompile(`^-(id|hash)-[A-Za-z0-9_-]+\.mp3$`)
var savedTag = regexp.MustCompile(`-lufs([0-9]+)\.mp3$`)

// unrecorded returns the names of the themes a source saved in a folder
// without having a record of them. It returns none when the folder also holds
// other audio, which is the user's.
func unrecorded(src *source, d destinations.Destination, readDir func(string) ([]os.DirEntry, error)) []string {
	if slices.ContainsFunc(src.engine.RecordsAt(d.LocalPath), func(r engine.Record) bool { return r.Status != engine.Failed }) {
		return nil
	}
	entries, err := readDir(filepath.Join(d.LocalPath, "theme-music"))
	if err != nil {
		return nil // existingAudio reports it
	}
	var names []string
	var records []engine.Record
	for _, f := range entries {
		if rest, ok := strings.CutPrefix(f.Name(), src.name); ok && savedName.MatchString(rest) {
			names = append(names, f.Name())
			records = append(records, engine.Record{LocalPath: d.LocalPath, Filename: f.Name()})
		}
	}
	if len(names) == 0 || existingAudio(d, records, readDir) != "" || !src.engine.Owns(d) {
		return nil
	}
	return names
}

// savedTheme reads a theme's source and audio settings back from its name. A
// theme that is no longer selected gets its name as source, so that it counts
// as a changed selection.
func savedTheme(name, file string, candidates []Candidate) engine.Theme {
	t := engine.Theme{Filename: file, SourceID: sourceID(Candidate{ID: "file:" + file})}
	if m := savedTag.FindStringSubmatch(file); m != nil {
		t.Audio = "loudness:-" + m[1]
	}
	for _, c := range candidates {
		if c.ID != "" && strings.HasPrefix(file, name+"-"+filenameID(c.ID)+"-") {
			t.SourceID = sourceID(c)
			break
		}
	}
	return t
}

// recordsAt returns a folder's records. In a preview it adds those a run would
// make for its returned themes, and leaves out those a run would forget.
func (r *run) recordsAt(src *source, path string, readDir func(string) ([]os.DirEntry, error)) []engine.Record {
	records := src.engine.RecordsAt(path)
	if r.preview && replacedFolder(path, records, readDir) {
		records = nil
	}
	return append(records, r.returned[path]...)
}

// replacedFolder reports whether a folder holds neither the owner marker nor
// any recorded theme, so that a run forgets its records.
func replacedFolder(path string, records []engine.Record, readDir func(string) ([]os.DirEntry, error)) bool {
	if len(records) == 0 {
		return false
	}
	entries, err := readDir(path)
	if err != nil || slices.ContainsFunc(entries, func(f os.DirEntry) bool { return f.Name() == engine.OwnerMarker }) {
		return false
	}
	entries, err = readDir(filepath.Join(path, "theme-music"))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return !slices.ContainsFunc(entries, func(f os.DirEntry) bool {
		return slices.ContainsFunc(records, func(r engine.Record) bool { return r.Filename == f.Name() })
	})
}

// returned reports whether a source saved themes for these targets that are
// back without their records, so that the item keeps that source.
func returned(src *source, scan *destinations.Scan, targets []Target) bool {
	for _, t := range targets {
		dests, err := scan.Resolve(t.Season)
		if err != nil {
			continue // processTarget reports it
		}
		if slices.ContainsFunc(dests, func(d destinations.Destination) bool { return unrecorded(src, d, scan.ReadDir) != nil }) {
			return true
		}
	}
	return false
}

// adopt manages the themes again that the source saved in these folders before
// their records were lost, such as on a disk that was away. It returns the
// folders to go on with.
func (s *Server) adopt(r *run, src *source, row Row, dests []destinations.Destination, candidates []Candidate, readDir func(string) ([]os.DirEntry, error)) []destinations.Destination {
	var rest []destinations.Destination
	for _, d := range dests {
		names := unrecorded(src, d, readDir)
		if len(names) == 0 {
			rest = append(rest, d)
			continue
		}
		out := row
		out.Destination = d.ServerPath
		if r.preview {
			// Go on as the run would once Silo lists these themes.
			if r.returned == nil {
				r.returned = map[string][]engine.Record{}
			}
			for _, name := range names {
				out.Theme, out.Action, out.Reason = name, "would_adopt", "downloaded by this plugin before; a run manages it again"
				r.report.add(out)
				t := savedTheme(src.name, name, candidates)
				status := engine.Discovered
				if src.engine.Edited(d, name) {
					status = engine.Protected
				}
				r.returned[d.LocalPath] = append(r.returned[d.LocalPath], engine.Record{Destination: d, Provider: src.name, LibraryID: d.LibraryID, OwnerID: d.OwnerID, LocalPath: d.LocalPath, ServerPath: d.ServerPath, Fingerprint: d.Fingerprint, SourceID: t.SourceID, Audio: t.Audio, Filename: name, Status: status})
			}
			rest = append(rest, d)
			continue
		}
		var themes []engine.Theme
		for _, name := range names {
			themes = append(themes, savedTheme(src.name, name, candidates))
		}
		records, err := src.engine.Adopt(r.ctx, d, themes)
		if err != nil {
			s.log.Warn("cannot manage existing themes again", "item", row.Item, "season", row.Season, "error", err)
			out.Action, out.Reason = "refused", "cannot manage the existing themes again: "+err.Error()
			r.report.add(out)
			continue
		}
		s.log.Info("managing existing themes again", "item", row.Item, "season", row.Season, "destination", d.ServerPath, "themes", len(records))
		for _, rec := range records {
			if rec.Status != engine.Published {
				continue // edited, so it stays protected
			}
			// Silo usually lists them already; if not, later runs ask again.
			if _, err := s.discovered(r, src, rec); err != nil {
				r.report.Errors = append(r.report.Errors, err.Error())
			}
		}
		rest = append(rest, d)
	}
	return rest
}
