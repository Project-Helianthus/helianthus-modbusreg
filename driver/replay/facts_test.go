package replay

import (
	"slices"
	"testing"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type replayFactKey func(sem.FactCandidate, map[sem.ResourceID]sem.Resource) string

func batchFacts(t *testing.T, session *replaySession, batch sem.PublicationBatch, keyOf replayFactKey) map[string]any {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	return factValues(t, batch.FactUpserts, session.resources, keyOf)
}

func factValues(t *testing.T, facts []sem.FactCandidate, resources map[sem.ResourceID]sem.Resource, keyOf replayFactKey) map[string]any {
	t.Helper()
	values := make(map[string]any)
	for _, fact := range facts {
		key := keyOf(fact, resources)
		if _, found := values[key]; found {
			t.Fatalf("duplicate publication of %s", key)
		}
		values[key] = fact.Value
	}
	return values
}

func sortedFactKeys(facts map[string]any) []string {
	keys := make([]string, 0, len(facts))
	for key := range facts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Retirement is the contract session's generation withdrawal. The instance
// first closes its endpoint, then the session retires its committed candidates.
func (s *replaySession) retire(t *testing.T, prior []string, keyOf replayFactKey) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fenced {
		t.Fatal("cannot withdraw an active generation")
	}
	candidates := make([]sem.FactCandidate, 0, len(s.facts))
	for _, fact := range s.facts {
		candidates = append(candidates, fact)
	}
	keys := sortedFactKeys(factValues(t, candidates, s.resources, keyOf))
	if !slices.Equal(keys, prior) {
		t.Fatalf("fenced candidates: %v, want %v", keys, prior)
	}
	clear(s.facts)
	return keys
}

func factSet(keys []string) map[string]bool {
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}
