package destinations

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Silo's scanner honors three ignore files in library folders, and what they
// exclude is never cataloged, so it cannot be an unknown video either:
//
//   - .nomedia excludes the folder holding it and everything below.
//   - .ignore holds gitignore patterns, matched against paths relative to its
//     folder. An empty file, or one with no valid pattern, excludes its whole
//     folder, as in Jellyfin. Among .ignore patterns the last match wins, so a
//     deeper file or a later "!" line can bring an entry back.
//   - .siloignore holds glob patterns (filepath.Match) matched against paths
//     relative to its folder, as Plex's .plexignore does. Any match excludes
//     the entry.
//
// Rules apply to every folder below the one holding the file, and a folder
// that is excluded takes everything below it along.
const (
	noMediaFile    = ".nomedia"
	ignoreFile     = ".ignore"
	siloIgnoreFile = ".siloignore"
)

// ignoreRules holds one folder's .ignore and .siloignore patterns.
type ignoreRules struct {
	dir   string
	git   []gitPattern
	globs []string
}

// gitPattern is one .ignore line.
type gitPattern struct {
	segments []string // path.Match segments; "**" spans any number of folders
	negate   bool     // "!" brings back what an earlier pattern excluded
	dirOnly  bool     // a trailing "/" matches folders only
	anchored bool     // a "/" before the end matches from the file's folder
}

// folderRules adds dir's own ignore files to the rules it inherits. skip
// reports that dir is excluded with everything in it. Only regular files
// count. An ignore file that exists but cannot be read is an error: guessing
// what it excludes could hide an unknown video. .nomedia is always looked
// for, which also fails in a folder that can be listed but not entered. readDir,
// if set, then lists dir to save looking for the others where they are absent.
func folderRules(inherited []ignoreRules, dir string, readDir func(string) ([]fs.DirEntry, error)) (rules []ignoreRules, skip bool, err error) {
	read := func(name string) (string, bool, error) {
		p := filepath.Join(dir, name)
		st, e := os.Lstat(p)
		if errors.Is(e, fs.ErrNotExist) {
			return "", false, nil
		}
		if e != nil {
			return "", false, fmt.Errorf("read %s: %w", name, e)
		}
		if !st.Mode().IsRegular() {
			return "", false, nil
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return "", false, fmt.Errorf("read %s: %w", name, e)
		}
		return string(b), true, nil
	}
	if _, ok, e := read(noMediaFile); e != nil || ok {
		return inherited, ok, e
	}
	look := read
	if readDir != nil {
		// A folder that cannot be listed can still be excluded.
		if entries, e := readDir(dir); e == nil {
			look = func(name string) (string, bool, error) {
				if !listed(entries, name) {
					return "", false, nil
				}
				return read(name)
			}
		}
	}
	own := ignoreRules{dir: dir}
	text, ok, e := look(ignoreFile)
	if e != nil {
		return inherited, false, e
	}
	if ok {
		if own.git = parseGitPatterns(text); len(own.git) == 0 {
			return inherited, true, nil
		}
	}
	text, _, e = look(siloIgnoreFile)
	if e != nil {
		return inherited, false, e
	}
	own.globs = patternLines(text)
	if len(own.git) == 0 && len(own.globs) == 0 {
		return inherited, false, nil
	}
	// Copy so sibling folders never share an appended backing array.
	rules = append(append(make([]ignoreRules, 0, len(inherited)+1), inherited...), own)
	return rules, false, nil
}

// patternLines returns the trimmed lines of an ignore file, without blank
// lines and "#" comments.
func patternLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}

// parseGitPatterns reads .ignore lines, dropping the ones that are not valid
// patterns.
func parseGitPatterns(text string) []gitPattern {
	var patterns []gitPattern
	for _, line := range patternLines(text) {
		var p gitPattern
		line, p.negate = strings.CutPrefix(line, "!")
		line, p.dirOnly = strings.CutSuffix(line, "/")
		p.anchored = strings.Contains(line, "/")
		if line = strings.TrimPrefix(line, "/"); line == "" {
			continue
		}
		valid := true
		for _, segment := range strings.Split(line, "/") {
			if segment != "**" {
				var ok bool
				if segment, ok = globSegment(segment); !ok {
					valid = false
					break
				}
			}
			p.segments = append(p.segments, segment)
		}
		if valid {
			patterns = append(patterns, p)
		}
	}
	return patterns
}

// posixClasses are the character classes gitignore allows in brackets, as
// path.Match ranges.
var posixClasses = map[string]string{
	"alnum": "0-9A-Za-z", "alpha": "A-Za-z", "blank": " \t", "cntrl": "\x00-\x1f\x7f",
	"digit": "0-9", "graph": `\!-\~`, "lower": "a-z", "print": ` -\~`,
	"punct": "\\!-\\/\\:-\\@\\[-\\`\\{-\\~", "space": " \t\n\v\f\r", "upper": "A-Z",
	"xdigit": "0-9A-Fa-f",
}

// globSegment turns one gitignore path segment into a path.Match pattern.
// Only brackets differ: gitignore negates them with "!" as well as "^",
// takes POSIX classes such as [:digit:], and reads a leading "]" and a
// leading or trailing "-" literally. ok is false for an invalid segment.
func globSegment(segment string) (string, bool) {
	if segment == "" {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(segment); i++ {
		c := segment[i]
		switch {
		case c == '\\' && i+1 < len(segment):
			b.WriteString(segment[i : i+2])
			i++
		case c == '[':
			end, ok := bracket(&b, segment[i:])
			if !ok {
				return "", false
			}
			i += end
		default:
			b.WriteByte(c)
		}
	}
	out := b.String()
	if _, e := path.Match(out, ""); e != nil {
		return "", false
	}
	return out, true
}

// bracket writes the bracket expression at the start of s as a path.Match
// class and returns the index of its closing "]".
func bracket(b *strings.Builder, s string) (int, bool) {
	b.WriteByte('[')
	i := 1
	if i < len(s) && (s[i] == '!' || s[i] == '^') {
		b.WriteByte('^')
		i++
	}
	for start := i; i < len(s); {
		c := s[i]
		switch {
		case c == ']' && i > start:
			b.WriteByte(']')
			return i, true
		case c == ']' || c == '-' && (i == start || i+1 < len(s) && s[i+1] == ']'):
			b.WriteByte('\\')
			b.WriteByte(c)
			i++
		case c == '\\' && i+1 < len(s):
			b.WriteString(s[i : i+2])
			i += 2
		case strings.HasPrefix(s[i:], "[:"):
			end := strings.Index(s[i+2:], ":]")
			if end < 0 {
				return 0, false
			}
			ranges, ok := posixClasses[s[i+2:i+2+end]]
			if !ok {
				return 0, false
			}
			b.WriteString(ranges)
			i += end + 4
		default:
			b.WriteByte(c)
			i++
		}
	}
	return 0, false
}

// matches reports whether p matches rel, the entry's path segments relative
// to the .ignore file's folder. A pattern without a "/" before its end
// matches the entry's own name at any depth.
func (p gitPattern) matches(rel []string, dir bool) bool {
	if p.dirOnly && !dir {
		return false
	}
	if !p.anchored {
		rel = rel[len(rel)-1:]
	}
	return matchSegments(p.segments, rel)
}

// matchSegments matches path segments against pattern segments, where "**"
// stands for any number of folders. A trailing "**" needs at least one more
// segment, so "a/**" matches what is in a but not a itself.
func matchSegments(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			if len(pattern) == 1 {
				return len(name) > 0
			}
			for i := range len(name) + 1 {
				if matchSegments(pattern[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pattern[0], name[0]); !ok {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// ignored reports whether the rules exclude p, a file or folder below the
// folders they come from.
func ignored(rules []ignoreRules, p string, dir bool) bool {
	excluded := false
	for _, r := range rules {
		rel, e := filepath.Rel(r.dir, p)
		if e != nil || rel == "." || !Within(r.dir, p) {
			continue
		}
		for _, glob := range r.globs {
			if ok, _ := filepath.Match(glob, rel); ok {
				return true
			}
		}
		segments := strings.Split(filepath.ToSlash(rel), "/")
		for _, g := range r.git {
			if g.matches(segments, dir) {
				excluded = !g.negate
			}
		}
	}
	return excluded
}

// ownerRules reads the ignore files from libraryRoot down to owner, a folder
// at or below it, and returns the rules for what owner holds. skip reports
// that Silo excludes owner itself: it, or a folder above it, holds .nomedia
// or an .ignore without a valid pattern, matches a pattern, or has a name
// the scanner skips.
func (s *Scan) ownerRules(libraryRoot, owner string) (rules []ignoreRules, skip bool, err error) {
	if !Within(libraryRoot, owner) {
		return nil, false, nil
	}
	rel, _ := filepath.Rel(libraryRoot, owner)
	dir := libraryRoot
	parts := []string{}
	if rel != "." {
		parts = strings.Split(rel, string(filepath.Separator))
	}
	for i := 0; ; i++ {
		if i == len(parts) {
			return folderRules(rules, dir, s.ReadDir)
		}
		// Folders above the owner can hold a whole library, so they are not
		// listed.
		if rules, skip, err = folderRules(rules, dir, nil); err != nil || skip {
			return rules, skip, err
		}
		dir = filepath.Join(dir, parts[i])
		if skipped(parts[i], true) || ignored(rules, dir, true) {
			return rules, true, nil
		}
	}
}
