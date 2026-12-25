package anime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

func TestPlanLooksUpSeasonsTogether(t *testing.T) {
	interval := ratelimit.ExternalInterval
	ratelimit.ExternalInterval = 0
	defer func() { ratelimit.ExternalInterval = interval }()
	const n = 30
	var data strings.Builder
	data.WriteString(`{"$meta":{"schema_version":"3.0.3"}`)
	var targets []pluginapp.Target
	for i := 1; i <= n; i++ {
		item := siloapi.Item{ID: fmt.Sprint(i), TVDB: fmt.Sprint(i), Type: "series"}
		// Every third series has no mapping.
		if i%3 != 0 {
			fmt.Fprintf(&data, `,"tvdb_show:%d:s1":{"anidb:%d:R":{"1-12":"1-12"}}`, i, 1000+i)
		}
		targets = append(targets, pluginapp.Target{Item: item}, pluginapp.Target{Item: item, Season: &siloapi.Season{Number: 1}})
	}
	data.WriteString("}")
	run := func(plan bool) (got [][]pluginapp.Candidate, asked [][]int) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Variables struct{ IDs []int } }
			json.NewDecoder(r.Body).Decode(&req)
			asked = append(asked, req.Variables.IDs)
			var rows []string
			for _, id := range req.Variables.IDs {
				rows = append(rows, fmt.Sprintf(`{"id":%d,"resources":{"nodes":[{"site":"ANIDB","externalId":%d}]},"animethemes":[{"id":%d,"type":"OP","sequence":1,"slug":"OP1","animethemeentries":[{"id":1,"videos":{"nodes":[{"id":1,"overlap":"NONE","audio":{"id":%d,"link":"https://a.animethemes.moe/o.ogg","basename":"o.ogg","size":9}}]}}]}]}`, id, id, id, id))
			}
			fmt.Fprintf(w, `{"data":{"findAnimeByExternalSite":[%s]}}`, strings.Join(rows, ","))
		}))
		defer srv.Close()
		dir := t.TempDir()
		if e := os.WriteFile(filepath.Join(dir, "anibridge-v3.json"), []byte(data.String()), 0600); e != nil {
			t.Fatal(e)
		}
		cfg, _ := json.Marshal(ProviderConfig{SeriesFallback: map[string][]string{"3": {"5000"}}})
		p, e := New(pluginapp.Config{StateDir: dir, FFprobe: "ffprobe", AnimeProvider: cfg})
		if e != nil {
			t.Fatal(e)
		}
		a := p.(*Adapter)
		a.themes.BaseURL, a.themes.HTTP = srv.URL, srv.Client()
		if plan {
			// Planning must not resolve anything against mapping data that
			// the run has not updated yet, nor update it.
			a.Plan(targets)
			if len(asked) != 0 || !a.lastRefresh.IsZero() || a.mapping.HasSnapshots() {
				t.Fatalf("planning had side effects: %v", asked)
			}
		}
		useSaved(a)
		for _, target := range targets {
			candidates, e := a.Select(context.Background(), target)
			if e != nil {
				t.Fatal(e)
			}
			got = append(got, candidates)
		}
		return got, asked
	}
	got, asked := run(true)
	if len(asked) != 1 || len(asked[0]) != 21 {
		t.Fatalf("lookups: %v", asked)
	}
	want, asked := run(false)
	if len(asked) != 21 || !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates differ from single lookups:\n%v\n%v", got, want)
	}
}
