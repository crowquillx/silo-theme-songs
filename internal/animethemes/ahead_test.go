package animethemes

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

// aheadServer stands in for the service. fail, if set, may answer a request
// itself; it gets the request's number, from 1, and the IDs of a lookup.
type aheadServer struct {
	*httptest.Server
	mu      sync.Mutex
	batches [][]int // the IDs of each lookup, in order
	calls   int
	paged   map[int]bool // anime with a second page of videos
	fail    func(w http.ResponseWriter, call int, ids []int) bool
}

func newAheadServer(t *testing.T) *aheadServer {
	t.Helper()
	interval, failure := ratelimit.ExternalInterval, ratelimit.FailureDelay
	ratelimit.ExternalInterval, ratelimit.FailureDelay = 0, 0
	t.Cleanup(func() { ratelimit.ExternalInterval, ratelimit.FailureDelay = interval, failure })
	s := &aheadServer{paged: map[int]bool{}}
	video := func(id int) string {
		return fmt.Sprintf(`{"id":%d,"overlap":"NONE","audio":{"id":%d,"link":"https://a.animethemes.moe/%d.ogg","basename":"%d.ogg","filename":"%d","size":9}}`, id, id, id, id, id)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables struct {
				IDs   []int
				Entry int
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("not a GraphQL request")
		}
		ids := req.Variables.IDs
		s.mu.Lock()
		s.calls++
		call, fail := s.calls, s.fail
		if ids != nil {
			s.batches = append(s.batches, ids)
		}
		s.mu.Unlock()
		if fail != nil && fail(w, call, ids) {
			return
		}
		if strings.Contains(req.Query, "query Videos(") {
			fmt.Fprintf(w, `{"data":{"animethemeentryPagination":{"data":[{"id":%d,"videos":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}]}}}`, req.Variables.Entry, video(req.Variables.Entry+500000))
			return
		}
		// Every seventh ID is unknown; every fifth has two anime, listed in
		// descending order; 1001 and 1002 share one.
		rows := []string{}
		row := func(anime, id int, resources string) {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"title":{"romaji":"a%d"},"resources":{"pageInfo":{"hasNextPage":false},"nodes":[%s]},"animethemes":[{"id":%d,"type":"OP","sequence":1,"slug":"OP1","animethemeentries":[{"id":%d,"videos":{"pageInfo":{"hasNextPage":%t,"endCursor":"c"},"nodes":[%s]}}]}]}`, anime, anime, resources, anime, anime, s.paged[anime], video(anime)))
		}
		resource := func(id int) string { return fmt.Sprintf(`{"site":"ANIDB","externalId":%d}`, id) }
		for _, id := range slices.Backward(ids) {
			switch {
			case id == 1001 || id == 1002:
				if id == 1002 || !slices.Contains(ids, 1002) {
					row(1001, id, resource(1001)+","+resource(1002))
				}
			case id%7 == 0:
			default:
				if id%5 == 0 {
					row(id+100000, id, resource(id))
				}
				row(id, id, resource(id))
			}
		}
		fmt.Fprintf(w, `{"data":{"findAnimeByExternalSite":[%s]}}`, strings.Join(rows, ","))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *aheadServer) client() *Client {
	c := NewClient(s.Client())
	c.BaseURL = s.URL
	return c
}

// announce plans the lookups on c, handing them out one by one.
func announce(c *Client, lookups [][]int) {
	c.ReadAhead(func() []int {
		if len(lookups) == 0 {
			return nil
		}
		ids := lookups[0]
		lookups = lookups[1:]
		return ids
	})
}

// look makes each lookup in turn, as a run does, after announcing them all.
func look(c *Client, plan bool, lookups [][]int) (got []map[int][]Anime, failed []string) {
	if plan {
		announce(c, lookups)
	}
	for _, ids := range lookups {
		found, e := c.LookupAniDB(context.Background(), ids)
		got = append(got, found)
		if e != nil {
			failed = append(failed, fmt.Sprint(ids, e))
		}
	}
	return got, failed
}

func seasons(n int) [][]int {
	var out [][]int
	for i := range n {
		out = append(out, []int{1001 + i})
	}
	return out
}

func refuse(w http.ResponseWriter) bool {
	fmt.Fprint(w, `{"errors":[{"message":"Internal server error"}]}`)
	return true
}

func TestReadAheadAnswersLikeSingleLookups(t *testing.T) {
	lookups := append(seasons(60), []int{2010, 2003}, []int{1001}, []int{2003, 2004})
	single, ahead := newAheadServer(t), newAheadServer(t)
	want, _ := look(single.client(), false, lookups)
	got, failed := look(ahead.client(), true, lookups)
	if failed != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("answers differ from single lookups: %v", failed)
	}
	if single.calls != 62 || ahead.calls != 3 {
		t.Fatalf("requests: %d alone, %d ahead", single.calls, ahead.calls)
	}
	// Only the seasons' own IDs are asked for, 25 at a time.
	if n := len(slices.Concat(ahead.batches...)); n != 63 || len(ahead.batches[0]) != 25 {
		t.Fatalf("asked for %d IDs: %v", n, ahead.batches)
	}
}

func TestReadAheadWaitsForALookup(t *testing.T) {
	s := newAheadServer(t)
	c := s.client()
	if look(c, true, nil); s.calls != 0 {
		t.Fatal("a plan alone sent a request")
	}
	// A lookup that is not planned still works, and a later plan replaces
	// this one.
	look(c, true, seasons(3))
	look(c, true, [][]int{{3001}, {3002}})
	if got := fmt.Sprint(s.batches); got != "[[1001 1002 1003] [3001 3002]]" {
		t.Fatalf("batches: %s", got)
	}
}

func TestReadAheadFallsBack(t *testing.T) {
	const n = 60
	drop := func(w http.ResponseWriter) bool {
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return true
	}
	for _, c := range []struct {
		name string
		fail func(w http.ResponseWriter, call int, ids []int) bool
		// failed is how many lookups end in an error, calls how many requests
		// may be sent. Without reading ahead there are 60.
		failed, calls int
	}{
		{"one ID always fails", func(w http.ResponseWriter, _ int, ids []int) bool {
			return slices.Contains(ids, 1031) && refuse(w)
		}, 1, 15},
		{"every batch fails", func(w http.ResponseWriter, _ int, ids []int) bool {
			return len(ids) > 1 && refuse(w)
		}, 0, n + maxSpare},
		{"only small batches work", func(w http.ResponseWriter, _ int, ids []int) bool {
			return len(ids) > 5 && refuse(w)
		}, 0, 20},
		{"everything is refused", func(w http.ResponseWriter, _ int, ids []int) bool {
			return refuse(w)
		}, n, n + maxSpare},
		{"every connection drops", func(w http.ResponseWriter, _ int, ids []int) bool {
			return drop(w)
		}, n, n + maxSpare},
		{"one connection drops", func(w http.ResponseWriter, call int, ids []int) bool {
			return call == 1 && drop(w)
		}, 0, 10},
		{"one request hangs", func(w http.ResponseWriter, call int, ids []int) bool {
			if call == 1 {
				time.Sleep(400 * time.Millisecond)
			}
			return false
		}, 0, 10},
		{"one 429", func(w http.ResponseWriter, call int, ids []int) bool {
			if call == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			}
			return call == 1
		}, 0, 5},
		{"a long 429", func(w http.ResponseWriter, call int, ids []int) bool {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}, n, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAheadServer(t)
			s.fail = c.fail
			client := s.client()
			if c.name == "one request hangs" {
				client.HTTP.Timeout = 300 * time.Millisecond
			}
			got, failed := look(client, true, seasons(n))
			s.mu.Lock()
			calls := s.calls
			s.fail = nil
			s.mu.Unlock()
			if len(failed) != c.failed || calls > c.calls {
				t.Fatalf("%d lookups failed, want %d; %d requests, want at most %d: %v", len(failed), c.failed, calls, c.calls, failed)
			}
			want, _ := look(s.client(), false, seasons(n))
			for i := range got {
				if got[i] != nil && !reflect.DeepEqual(got[i], want[i]) {
					t.Fatalf("lookup %d differs: %+v, want %+v", i, got[i], want[i])
				}
			}
		})
	}
}

// A planned season whose folder is refused is never looked up. After its batches
// failed it cannot join another, and the seasons behind it still must.
func TestReadAheadPassesOverUnusedLookups(t *testing.T) {
	const n = 200
	s := newAheadServer(t)
	s.fail = func(w http.ResponseWriter, _ int, ids []int) bool {
		return slices.Contains(ids, 1002) && refuse(w)
	}
	c := s.client()
	planned := append(seasons(n), make([]int, aheadSize+1)) // and one too big for any batch
	for i := range planned[n] {
		planned[n][i] = 5001 + i
	}
	planned[2], planned[n] = planned[n], planned[2]
	announce(c, planned)
	for i, ids := range planned {
		if i == 1 || i == 2 {
			continue
		}
		if _, e := c.LookupAniDB(context.Background(), ids); e != nil {
			t.Fatal(ids, e)
		}
	}
	if s.calls > 20 {
		t.Fatalf("%d requests for %d seasons", s.calls, n)
	}
}

// An anime with more pages is left to its own lookup, which has the whole page
// budget, so many of them in one batch cannot use it up.
func TestReadAheadLeavesPagesToTheLookup(t *testing.T) {
	run := func(plan bool) (*aheadServer, []map[int][]Anime) {
		s := newAheadServer(t)
		for _, id := range []int{1003, 1004, 1006} {
			s.paged[id] = true
		}
		c := s.client()
		c.MaxPages = 1
		got, failed := look(c, plan, seasons(25))
		if failed != nil {
			t.Fatal(failed)
		}
		return s, got
	}
	single, want := run(false)
	ahead, got := run(true)
	if !reflect.DeepEqual(got, want) || len(got[2][1003][0].Themes[0].Entries[0].Videos) != 2 {
		t.Fatalf("paged answers differ: %+v", got[2])
	}
	if ahead.calls > 10 || single.calls != 28 {
		t.Fatalf("requests: %d alone, %d ahead", single.calls, ahead.calls)
	}
}

// Whatever fails and however lookups overlap, the answers match those of
// single lookups and the requests stay within maxSpare of them.
func TestReadAheadNeverCostsMore(t *testing.T) {
	for seed := range int64(10) {
		r := rand.New(rand.NewSource(seed))
		var lookups [][]int
		for range 1 + r.Intn(80) {
			ids := []int{}
			for range 1 + r.Intn(3) {
				ids = append(ids, 1001+r.Intn(150))
			}
			lookups = append(lookups, ids)
		}
		poison := map[int]bool{}
		single, ahead := newAheadServer(t), newAheadServer(t)
		rate := r.Float64() * r.Float64()
		for id := 1001; id <= 1150; id++ {
			poison[id] = r.Float64() < rate
			single.paged[id] = r.Float64() < rate/2
		}
		ahead.paged = single.paged
		single.fail = func(w http.ResponseWriter, _ int, ids []int) bool {
			return slices.ContainsFunc(ids, func(id int) bool { return poison[id] }) && refuse(w)
		}
		ahead.fail = single.fail
		want, wantFailed := look(single.client(), false, lookups)
		got, gotFailed := look(ahead.client(), true, lookups)
		if ahead.calls > single.calls+maxSpare {
			t.Fatalf("seed %d: %d requests, %d with single lookups", seed, ahead.calls, single.calls)
		}
		if !reflect.DeepEqual(got, want) || !slices.Equal(gotFailed, wantFailed) {
			t.Fatalf("seed %d: answers differ\n%v\n%v", seed, gotFailed, wantFailed)
		}
	}
}

func TestReadAheadDropsExpiredAnswers(t *testing.T) {
	s := newAheadServer(t)
	c := s.client()
	c.PositiveTTL, c.NegativeTTL = time.Millisecond, time.Hour
	look(c, false, [][]int{{1003}, {1008}}) // 1008 has no anime
	time.Sleep(5 * time.Millisecond)
	c.ReadAhead(func() []int { return nil })
	if _, kept := c.cache[1008]; len(c.cache) != 1 || !kept {
		t.Fatalf("cache after a new plan: %v", c.cache)
	}
}
