package animethemes

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

// aheadSize is the most AniDB IDs asked for at once when reading ahead. The
// service accepts 100, but takes longer for each one and has to finish within
// the request timeout; at 25 nearly all of the per-season wait is gone.
const aheadSize = 25

// smallAheadSize is the size tried after a larger batch failed. When that
// fails too, its lookups are sent one by one.
const smallAheadSize = 5

// maxSpare bounds what reading ahead may cost. Each batch spends one, and each
// lookup it saves a request returns one, so a plan never sends more than this
// many requests beyond one per lookup, however often batches fail.
const maxSpare = 4

// readAhead is the state of Client.ReadAhead. mu is held while a batch is
// sent; spare is guarded by Client.mu.
type readAhead struct {
	mu      sync.Mutex
	next    func() []int
	pending []planned
	spare   int
}

// planned is the ID list of one coming lookup and the largest batch it may
// join.
type planned struct {
	ids   []int
	limit int
}

// ReadAhead announces coming lookups: next returns the IDs of each in turn, or
// nil while there is none. When a lookup has to ask the service, the ones after
// it join the same request.
func (c *Client) ReadAhead(next func() []int) {
	c.ahead.mu.Lock()
	defer c.ahead.mu.Unlock()
	c.ahead.next, c.ahead.pending = next, nil
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ahead.spare = maxSpare
	now := time.Now()
	for id, entry := range c.cache {
		if !now.Before(entry.expiry) {
			delete(c.cache, id)
		}
	}
}

// readAhead looks up keys together with the planned lookups after it, and
// reports whether it stored any answers. Errors are not returned: the caller
// asks for whatever is still missing by itself, as it would without a plan.
func (c *Client) readAhead(ctx context.Context, keys []int) bool {
	a := &c.ahead
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next == nil {
		return false
	}
	limit := aheadSize
	if i := slices.IndexFunc(a.pending, func(p planned) bool { return slices.Equal(p.ids, keys) }); i >= 0 {
		limit = a.pending[i].limit
		a.pending = slices.Delete(a.pending, i, i+1)
	}
	for {
		ids, joined := c.fillBatch(keys, limit)
		if len(joined) == 0 || c.throttled(ctx) || !c.spend() {
			return false
		}
		answers, e := c.lookupBatch(ctx, ids, true)
		if e == nil {
			c.store(answers, true)
			for _, i := range slices.Backward(joined) {
				a.pending = slices.Delete(a.pending, i, i+1)
			}
			return true
		}
		if errors.Is(e, errThrottled) || ctx.Err() != nil {
			// The size of the batch is not the problem.
			return false
		}
		limit = 1
		if len(ids) > smallAheadSize {
			limit = smallAheadSize
		}
		for _, i := range joined {
			a.pending[i].limit = limit
		}
	}
}

// fillBatch returns the IDs of keys and of the first pending lookups that fit
// a batch of limit IDs, without those already answered, and the positions of
// the pending lookups that joined. It passes over a lookup that cannot share
// this batch: the run may never ask for it, and it must not hold up the rest.
func (c *Client) fillBatch(keys []int, limit int) (ids, joined []int) {
	a := &c.ahead
	ids = c.unanswered(keys)
	for i := 0; len(ids) < limit; {
		if i == len(a.pending) {
			next := a.next()
			if len(next) == 0 {
				return ids, joined
			}
			next = slices.Clone(next)
			slices.Sort(next)
			a.pending = append(a.pending, planned{slices.Compact(next), aheadSize})
		}
		p := a.pending[i]
		var more []int
		for _, id := range c.unanswered(p.ids) {
			if !slices.Contains(ids, id) {
				more = append(more, id)
			}
		}
		switch {
		case len(more) == 0:
			// Answered already, or by this batch.
			a.pending = slices.Delete(a.pending, i, i+1)
		case len(ids)+len(more) > p.limit || len(more) >= limit:
			i++
		case len(ids)+len(more) > limit:
			return ids, joined
		default:
			ids = append(ids, more...)
			joined = append(joined, i)
			limit = min(limit, p.limit)
			i++
		}
	}
	return ids, joined
}

func (c *Client) unanswered(ids []int) []int {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []int
	for _, id := range ids {
		if hit, ok := c.cache[id]; validID(id) && (!ok || !now.Before(hit.expiry)) {
			out = append(out, id)
		}
	}
	return out
}

// spend takes one request from the spare ones, if any is left.
func (c *Client) spend() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ahead.spare <= 0 {
		return false
	}
	c.ahead.spare--
	return true
}

// throttled reports a rate limit cooldown that no request made now outlasts.
func (c *Client) throttled(ctx context.Context) bool {
	endpoint, e := c.endpoint()
	if e != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return ratelimit.Waiting(ctx, endpoint)
}
