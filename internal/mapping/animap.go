package mapping

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// animap (https://github.com/cplieger/animap) states, per AniDB episode,
// where it lands on TheTVDB and which TMDB movie it is. It holds no TMDB TV or
// IMDb ids, so it answers TVDB seasons and TMDB movies only.

// MaxAnimapBytes is animap's own cap on a release file.
const MaxAnimapBytes = 32 << 20

// AnimapName names animap in Source.Name and Match.Source.
const AnimapName = "animap"

type tvdbSeason struct{ series, season int32 }

// animapHit is one AniDB anime landing on one TVDB season.
type animapHit struct {
	anidb   int32
	regular bool // false: only special episodes land here (season 0)
	unknown bool // a landing rests only on Anime-Lists' default
	spans   []Span
}

// Placed kinds: an anime whose regular (and special) episodes animap states
// in full, so a fallback that puts it somewhere animap does not is wrong.
const (
	placedRegular uint8 = 1 << iota
	placedSpecial
)

// Animap is the compact index of an animap.json release.
type Animap struct {
	Source      Source
	GeneratedAt time.Time
	Rows        int
	seasons     map[tvdbSeason][]animapHit
	placed      map[int32]uint8
	movies      map[int32][]int32
}

type animapTarget struct {
	Series  *int64 `json:"series"`
	Season  *int64 `json:"season"`
	Episode *int64 `json:"episode"`
	Default *bool  `json:"default"`
}
type animapRun struct {
	Kind       string          `json:"kind"`
	Start      int64           `json:"start"`
	End        int64           `json:"end"`
	TVDB       *[]animapTarget `json:"tvdb"`
	TMDBMovies []int64         `json:"tmdb_movies"`
}
type animapRow struct {
	AniDB          int64            `json:"anidb_id"`
	TVDB           int64            `json:"tvdb_id"`
	Last           map[string]int64 `json:"last"`
	EpisodesListed bool             `json:"episodes_listed"`
	Episodes       []animapRun      `json:"episodes"`
}

const animapMaxNumber = 1 << 20

var animapKinds = []string{"regular", "special", "credit", "promotion", "parody", "other"}

// ParseAnimap reads a version 2 animap.json and keeps only what season and
// movie lookups need. It streams the anime table, so the decoded rows never
// sit in memory together.
func ParseAnimap(data []byte) (*Animap, error) {
	if len(data) == 0 || len(data) > MaxAnimapBytes {
		return nil, errors.New("animap file size out of bounds")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if t, e := dec.Token(); e != nil || t != json.Delim('{') {
		return nil, errors.New("animap: not a JSON object")
	}
	out := &Animap{Source: Source{Name: AnimapName, SHA256: hash(data)}, seasons: map[tvdbSeason][]animapHit{}, placed: map[int32]uint8{}, movies: map[int32][]int32{}}
	seen := map[string]bool{}
	first := true
	prev := int64(0)
	for dec.More() {
		t, e := dec.Token()
		if e != nil {
			return nil, fmt.Errorf("animap: %w", e)
		}
		key, _ := t.(string)
		if seen[key] {
			return nil, fmt.Errorf("animap: repeated member %q", key)
		}
		seen[key] = true
		if first && key != "version" {
			return nil, errors.New("animap: version is not the first member")
		}
		first = false
		switch key {
		case "version":
			var v json.Number
			if e = dec.Decode(&v); e != nil || v.String() != "2" {
				return nil, fmt.Errorf("animap: unsupported version %s", v)
			}
		case "generated_at":
			var s string
			if e = dec.Decode(&s); e != nil {
				return nil, fmt.Errorf("animap generated_at: %w", e)
			}
			at, e := time.Parse(time.RFC3339, s)
			if e != nil {
				return nil, fmt.Errorf("animap generated_at: %w", e)
			}
			out.GeneratedAt = at.UTC()
		case "sources":
			var s map[string]json.RawMessage
			if e = dec.Decode(&s); e != nil {
				return nil, fmt.Errorf("animap sources: %w", e)
			}
			// The earlier version 2 shape named its inputs here and carried
			// TMDB TV ids on its rows; its placements read differently.
			for _, old := range []string{"anime_offline_database", "anime_lists", "anidb_mirror", "overlay"} {
				if _, ok := s[old]; ok {
					return nil, errors.New("animap: earlier version 2 shape")
				}
			}
		case "attribution":
			var a struct {
				License         string `json:"license"`
				ContentsLicense string `json:"contents_license"`
			}
			if e = dec.Decode(&a); e != nil {
				return nil, fmt.Errorf("animap attribution: %w", e)
			}
			if a.License != "ODbL-1.0" || a.ContentsLicense != "DbCL-1.0" {
				return nil, errors.New("animap: unexpected data licence")
			}
		case "anime":
			if t, e = dec.Token(); e != nil || t != json.Delim('[') {
				return nil, errors.New("animap: anime is not an array")
			}
			for dec.More() {
				var row animapRow
				if e = dec.Decode(&row); e != nil {
					return nil, fmt.Errorf("animap anime row after %d: %w", prev, e)
				}
				if row.AniDB <= prev || row.AniDB > 1<<31-1 {
					return nil, fmt.Errorf("animap: anime %d out of order", row.AniDB)
				}
				prev = row.AniDB
				if e = out.add(row); e != nil {
					return nil, fmt.Errorf("animap anime %d: %w", row.AniDB, e)
				}
				out.Rows++
			}
			if _, e = dec.Token(); e != nil {
				return nil, fmt.Errorf("animap: %w", e)
			}
		default:
			// entries and any member added within version 2 are not needed.
			var skip json.RawMessage
			if e = dec.Decode(&skip); e != nil {
				return nil, fmt.Errorf("animap %s: %w", key, e)
			}
		}
	}
	if t, e := dec.Token(); e != nil || t != json.Delim('}') {
		return nil, errors.New("animap: truncated document")
	}
	if _, e := dec.Token(); e == nil {
		return nil, errors.New("animap: data after the document")
	}
	for _, k := range []string{"version", "generated_at", "sources", "attribution", "anime", "entries"} {
		if !seen[k] {
			return nil, fmt.Errorf("animap: missing %s", k)
		}
	}
	if out.Rows == 0 {
		return nil, errors.New("animap: no anime rows")
	}
	for k, hits := range out.seasons {
		for i := range hits {
			hits[i].spans = mergeSpans(hits[i].spans)
		}
		// Order a season's anime by where they start on it.
		slices.SortFunc(hits, func(a, b animapHit) int {
			if a.spans[0].First != b.spans[0].First {
				return a.spans[0].First - b.spans[0].First
			}
			return int(a.anidb) - int(b.anidb)
		})
		out.seasons[k] = slices.Clip(hits)
	}
	return out, nil
}

func validNumber(n int64) bool { return n >= 1 && n <= animapMaxNumber }

// add indexes one anime row and checks the rules a lookup relies on.
func (x *Animap) add(row animapRow) error {
	if row.TVDB < 0 || row.TVDB > 1<<31-1 {
		return errors.New("invalid tvdb_id")
	}
	for k, n := range row.Last {
		if slices.Contains(animapKinds, k) && !validNumber(n) {
			return fmt.Errorf("invalid last %s", k)
		}
	}
	// unstated[k]: an episode of kind k has no statement on the row's series.
	unstated := map[string]bool{}
	runs := map[string]bool{}
	for _, run := range row.Episodes {
		if !slices.Contains(animapKinds, run.Kind) {
			return fmt.Errorf("unknown kind %q", run.Kind)
		}
		if !validNumber(run.Start) || !validNumber(run.End) || run.Start > run.End {
			return fmt.Errorf("invalid run %d-%d", run.Start, run.End)
		}
		runs[run.Kind] = true
		for _, m := range run.TMDBMovies {
			if m < 1 || m > 1<<31-1 {
				return errors.New("invalid TMDB movie")
			}
			if run.Kind == "regular" || run.Kind == "special" {
				ids := x.movies[int32(m)]
				if !slices.Contains(ids, int32(row.AniDB)) {
					x.movies[int32(m)] = append(ids, int32(row.AniDB))
				}
			}
		}
		if run.TVDB == nil {
			// No tvdb member: nothing stated on the row's series, or not on
			// TheTVDB at all for a row with no series.
			if row.TVDB != 0 {
				unstated[run.Kind] = true
			}
			continue
		}
		if row.TVDB == 0 && len(*run.TVDB) == 0 {
			return errors.New("empty tvdb on a row with no series")
		}
		for _, t := range *run.TVDB {
			if t.Season == nil || t.Episode == nil || *t.Season < 0 || *t.Season > animapMaxNumber || !validNumber(*t.Episode) || *t.Episode+run.End-run.Start > animapMaxNumber {
				return errors.New("invalid target")
			}
			series := row.TVDB
			if t.Series != nil {
				if *t.Series < 1 || *t.Series > 1<<31-1 || *t.Series == row.TVDB {
					return errors.New("invalid target series")
				}
				series = *t.Series
			}
			if series == 0 {
				return errors.New("target without series")
			}
			if t.Default != nil && !*t.Default {
				return errors.New("invalid default flag")
			}
			if run.Kind != "regular" && !(run.Kind == "special" && *t.Season == 0) {
				continue
			}
			first := int(*t.Episode)
			x.hit(tvdbSeason{int32(series), int32(*t.Season)}, int32(row.AniDB), run.Kind == "regular", t.Default != nil, Span{First: first, Last: first + int(run.End-run.Start)})
		}
	}
	var placed uint8
	for bit, kind := range map[uint8]string{placedRegular: "regular", placedSpecial: "special"} {
		// Episodes 1 to last that no run names land nowhere; with AniDB's
		// list held, so does any other number. Without a last, a list or a
		// run, the row says nothing about the kind.
		if !unstated[kind] && (row.Last[kind] > 0 || row.EpisodesListed || runs[kind]) {
			placed |= bit
		}
	}
	if placed != 0 {
		x.placed[int32(row.AniDB)] = placed
	}
	return nil
}

func (x *Animap) hit(k tvdbSeason, anidb int32, regular, unknown bool, s Span) {
	hits := x.seasons[k]
	for i := range hits {
		if hits[i].anidb == anidb {
			hits[i].regular = hits[i].regular || regular
			hits[i].unknown = hits[i].unknown || unknown
			hits[i].spans = append(hits[i].spans, s)
			return
		}
	}
	x.seasons[k] = append(hits, animapHit{anidb: anidb, regular: regular, unknown: unknown, spans: []Span{s}})
}

func mergeSpans(in []Span) []Span {
	slices.SortFunc(in, func(a, b Span) int { return a.First - b.First })
	out := in[:0]
	for _, s := range in {
		if n := len(out); n > 0 && s.First <= out[n-1].Last+1 {
			out[n-1].Last = max(out[n-1].Last, s.Last)
			continue
		}
		out = append(out, s)
	}
	return slices.Clip(out)
}

// resolve answers a TVDB season or a TMDB movie. Missing means animap places
// nothing there; the caller decides whether a fallback may answer.
func (x *Animap) resolve(q Query) Result {
	out := Result{Status: Missing, Provenance: x.Source}
	id, e := strconv.Atoi(q.ID)
	if e != nil || id <= 0 || id > 1<<31-1 {
		return out
	}
	switch q.Provider {
	case "tmdb_movie":
		for _, a := range x.movies[int32(id)] {
			out.Matches = append(out.Matches, Match{AniDBID: strconv.Itoa(int(a)), Scope: "R", Source: AnimapName, CoverageUnknown: true})
		}
	case "tvdb_show":
		if q.Season < 0 || q.Season > animapMaxNumber {
			return out
		}
		for _, h := range x.seasons[tvdbSeason{int32(id), int32(q.Season)}] {
			m := Match{AniDBID: strconv.Itoa(int(h.anidb)), Scope: "R", Source: AnimapName, Coverage: slices.Clone(h.spans), CoverageUnknown: h.unknown}
			if !h.regular {
				m.Scope = "S"
			}
			if len(q.Episodes) > 0 && !slices.ContainsFunc(q.Episodes, func(ep int) bool {
				return slices.ContainsFunc(m.Coverage, func(s Span) bool { return covers(s, ep) })
			}) {
				continue
			}
			out.Matches = append(out.Matches, m)
		}
	}
	if len(out.Matches) > 0 {
		out.Status = Resolved
	}
	return out
}

// screen drops fallback matches for anime animap places in full: animap
// states where their episodes land, and it is not on this season.
func (x *Animap) screen(r Result, season int) (Result, []string) {
	need := placedRegular
	if season == 0 {
		need |= placedSpecial
	}
	var kept []Match
	var dropped []string
	for _, m := range r.Matches {
		id, e := strconv.Atoi(m.AniDBID)
		if e == nil && id > 0 && id <= 1<<31-1 && x.placed[int32(id)]&need == need {
			if !slices.Contains(dropped, m.AniDBID) {
				dropped = append(dropped, m.AniDBID)
			}
			continue
		}
		kept = append(kept, m)
	}
	if len(dropped) == 0 {
		return r, nil
	}
	r.Matches = kept
	return classify(r), dropped
}

// ParseSHA256Sidecar reads a "<hex>  <name>" checksum file.
func ParseSHA256Sidecar(data []byte) (string, error) {
	f := strings.Fields(string(data))
	if len(f) == 0 || len(f[0]) != 64 {
		return "", errors.New("invalid SHA-256 sidecar")
	}
	if _, e := hex.DecodeString(f[0]); e != nil {
		return "", errors.New("invalid SHA-256 sidecar")
	}
	return strings.ToLower(f[0]), nil
}
