package pluginapp

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

type planningProvider struct {
	fakeProvider
	plans [][]string
	asked []string
}

func targetName(t Target) string {
	if t.Season == nil {
		return t.Item.ID
	}
	return fmt.Sprintf("%s:s%d", t.Item.ID, t.Season.Number)
}

func (p *planningProvider) Plan(targets []Target) {
	names := []string{}
	for _, t := range targets {
		names = append(names, targetName(t))
	}
	p.plans = append(p.plans, names)
}

func (p *planningProvider) Select(ctx context.Context, t Target) ([]Candidate, error) {
	p.asked = append(p.asked, targetName(t))
	return p.fakeProvider.Select(ctx, t)
}

func TestRunPlansAnimeTargets(t *testing.T) {
	silo := newFakeSilo(t, "series")
	for _, id := range []string{"a", "b", "excluded", "western"} {
		silo.addSeries(id, "Show "+id, "1")
	}
	general := &fakeProvider{staged: stagedAudio(t)}
	anime := &planningProvider{fakeProvider: fakeProvider{staged: stagedAudio(t), claims: map[string]bool{}}}
	s, cfg := newTestServer(t, silo, general, anime)
	cfg.ExcludeItems = []string{"excluded"}
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	// ThemerrDB takes "western" first, so AnimeThemes is never asked for it.
	s.Execute(context.Background(), "sync", map[string][]string{"lib": {"western"}})
	if got := fmt.Sprint(anime.plans); got != "[[western western:s1] []]" {
		t.Fatalf("plan for a new item: %s", got)
	}
	anime.plans, anime.claims = nil, map[string]bool{"a": true, "b": true, "western": true}

	// A run for new items plans those items only.
	s.Execute(context.Background(), "preview", map[string][]string{"lib": {"b"}})
	if got := fmt.Sprint(anime.plans, anime.asked); got != "[[b b:s1] []] [b b:s1]" {
		t.Fatalf("plan for a new item: %s", got)
	}
	anime.plans, anime.asked = nil, nil

	s.Execute(context.Background(), "preview", nil)
	if len(anime.plans) != 2 || !slices.Equal(anime.plans[0], []string{"a", "a:s1", "b", "b:s1"}) || !slices.Equal(anime.plans[0], anime.asked) || len(anime.plans[1]) != 0 {
		t.Fatalf("planned %v, asked for %v", anime.plans, anime.asked)
	}
}
