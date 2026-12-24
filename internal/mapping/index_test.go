package mapping

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

const indexAniBridge = `{"$meta":{"schema_version":"3"},
"tvdb_show:10:s0":{"anidb:1:S":{"1-2":"1-2"}},
"tvdb_show:10:s1":{"anidb:1:R":{"1-12":"1-12"},"anidb:2:R":{"13-24":"1-12","25":null}},
"tvdb_show:10:s2":{"anidb:3:R":{"1-12":"1-12"},"anidb:4:R":{"12-20":"1-9"}},
"tvdb_show:11:s1":{"anidb:5:R":{"1-":"1-"},"anilist:9":{"1":"1"}},
"anidb:6:R":{"tmdb_show:10:s1":{"1-12":"1-12"},"tmdb_show:12:s1":{"1-4":"3-10|2"}},
"tvdb_show:012:s1":{"anidb:7:O":{"1-3":"1-2"}}}`

const indexAnimeLists = `<anime-list>
<anime anidbid="20" tvdbid="10" defaulttvdbseason="3"/>
<anime anidbid="21" tvdbid="10" defaulttvdbseason="3" episodeoffset="12"/>
<anime anidbid="22" tvdbid="10" defaulttvdbseason="3" episodeoffset="12"/>
<anime anidbid="23" tvdbid="10" defaulttvdbseason="3" episodeoffset="24" tmdbtv="12" tmdbseason="2"/>
<anime anidbid="23" tvdbid="10" defaulttvdbseason="3" episodeoffset="30"/>
<anime anidbid="24" tvdbid="11" defaulttvdbseason="4" episodeoffset="-3"><mapping-list>
 <mapping anidbseason="1" tvdbseason="5" start="1" end="6" offset="6"/>
 <mapping anidbseason="0" tvdbseason="0">;1-3;2-4;x-1;</mapping></mapping-list></anime>
<anime anidbid="25" tvdbid="11" defaulttvdbseason="4"><mapping-list>
 <mapping anidbseason="1" tvdbseason="4" start="1" end="12"/></mapping-list></anime>
<anime anidbid="26" tvdbid="11" defaulttvdbseason="4" episodeoffset="20"/>
<anime anidbid="0" tvdbid="11" defaulttvdbseason="4"/><anime anidbid="27" tvdbid="movie" defaulttvdbseason="1"/>
<anime anidbid="28" tvdbid="13" defaulttvdbseason="a"/><anime anidbid="29" tvdbid="13" defaulttvdbseason="1" episodeoffset="5"/>
</anime-list>`

// describeSeasons lists what a resolver says about every season in the
// fixtures, their neighbours, single episodes of them, and unusable IDs.
func describeSeasons(r *Resolver) string {
	var out strings.Builder
	for _, provider := range []string{"tvdb_show", "tmdb_show", "tmdb_movie", "imdb"} {
		for _, id := range []string{"9", "10", "11", "12", "012", "+12", "13", "14", "", "0", "-10", "10 ", "x", "99999999999999999999"} {
			for season := -1; season <= 6; season++ {
				for _, episodes := range [][]int{nil, {0}, {1}, {12}, {13}, {25, 99}} {
					got := r.Resolve(Query{Provider: provider, ID: id, Season: season, Episodes: episodes})
					if got.Status == Missing {
						continue
					}
					fmt.Fprintf(&out, "%s:%s:s%d %v %s %s %q", provider, id, season, episodes, got.Status, got.Provenance.Name, got.Reason)
					for _, m := range got.Matches {
						// AniBridge's own order of spans is not fixed.
						slices.SortFunc(m.Coverage, func(a, b Span) int { return a.First - b.First })
						fmt.Fprintf(&out, " %s:%s%v%v", m.AniDBID, m.Scope, m.Coverage, m.CoverageUnknown)
					}
					out.WriteByte('\n')
				}
			}
		}
	}
	return out.String()
}

// testdata/seasons.txt was written by the parser and resolver of 0.4.3, which
// compared every query with every relation.
func TestSeasonIndexAnswersAsTheFullScanDid(t *testing.T) {
	primary, err := ParseAniBridge([]byte(indexAniBridge))
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := ParseAnimeLists([]byte(indexAnimeLists))
	if err != nil {
		t.Fatal(err)
	}
	got := "both\n" + describeSeasons(NewResolver(primary, fallback)) + "anime-lists\n" + describeSeasons(NewResolver(nil, fallback))
	want, err := os.ReadFile("testdata/seasons.txt")
	if err != nil {
		t.Fatal(err)
	}
	g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		if i >= len(g) || i >= len(w) || g[i] != w[i] {
			t.Fatalf("line %d differs:\n got %q\nwant %q", i+1, g[min(i, len(g)):min(i+1, len(g))], w[min(i, len(w)):min(i+1, len(w))])
		}
	}
}

func TestUpdateSnapshotKeepsIdenticalBytes(t *testing.T) {
	data := []byte(indexAniBridge)
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(data) }))
	defer host.Close()
	s := NewStore(host.Client())
	held, got, err := s.UpdateAniBridge(t.Context(), host.URL, Meta{})
	if err != nil || got == nil || held.SHA256 != hash(data) || held.CheckedAt.IsZero() {
		t.Fatalf("first: %+v %v", held, err)
	}
	// The host sends no ETag, so the file comes again but is not parsed.
	first := s.primary
	again, got, err := s.UpdateAniBridge(t.Context(), host.URL, held)
	if err != nil || got != nil || s.primary != first || again.CheckedAt.Before(held.CheckedAt) {
		t.Fatalf("identical bytes: %+v %v", again, err)
	}
}
