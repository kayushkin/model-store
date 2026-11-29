package modelstore

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

// The tests in sync_preserve_test.go pin adoptUserSetFieldsFrom by itself. These
// pin the three places that call it: each drives the real sync function against
// a stand-in server that answers with a row already in the store, then reads the
// row back. So deleting the call from one sync function, or deleting OpenAI's
// own two carry-over lines, reddens the test for that provider.
//
// Who owns Name and MaxTokens differs by provider, and each test states it:
// Anthropic and Google send both on every sync and win; OpenAI sends neither, so
// the stored values must survive.

// syncCallSiteCase is one provider's sync run against one stored row.
type syncCallSiteCase struct {
	stored   Model
	endpoint *string
	// answer is the stand-in server's whole response body. It describes the
	// stored model with a Name and MaxTokens that differ from the stored ones,
	// where the provider sends those fields at all.
	answer string
	run    func(s *Store) (*SyncResult, error)
}

// runSyncAgainstStoredRow seeds the stored row, points the provider's endpoint
// at a stand-in server, runs the sync and returns the row as the store now has
// it.
func runSyncAgainstStoredRow(t *testing.T, c syncCallSiteCase) Model {
	t.Helper()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, c.answer)
	}))
	t.Cleanup(ts.Close)

	realEndpoint := *c.endpoint
	*c.endpoint = ts.URL
	t.Cleanup(func() { *c.endpoint = realEndpoint })

	s := tempStore(t)
	seedProviderWithModels(t, s, c.stored.Provider, c.stored)

	result, err := c.run(s)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Updated != 1 || result.Added != 0 {
		t.Fatalf("sync reported %d updated and %d added, want 1 and 0: the stand-in answer "+
			"did not reach the stored row, so nothing below would test the call site",
			result.Updated, result.Added)
	}

	// Read back through Models, not ResolveModel: ResolveModel's row carries no
	// aliases, so it would report every alias as erased.
	models, err := s.Models(c.stored.Provider)
	if err != nil {
		t.Fatalf("Models(%s) after sync: %v", c.stored.Provider, err)
	}
	for _, m := range models {
		if m.ID == c.stored.ID {
			return m
		}
	}
	t.Fatalf("model %s is gone from the store after sync", c.stored.ID)
	return Model{}
}

// assertUserSetFieldsSurvived checks the six fields a person sets, one subtest
// each, so a failure names the field the call site lost.
func assertUserSetFieldsSurvived(t *testing.T, stored, after Model) {
	t.Helper()
	cases := []struct {
		field     string
		got, want any
	}{
		{"Enabled", after.Enabled, stored.Enabled},
		{"Priority", after.Priority, stored.Priority},
		{"InputCost", after.InputCost, stored.InputCost},
		{"OutputCost", after.OutputCost, stored.OutputCost},
		// Models reads aliases with no ORDER BY, so compare them as a set.
		{"Aliases", sortedCopy(after.Aliases), sortedCopy(stored.Aliases)},
		{"ShortName", after.ShortName, stored.ShortName},
	}
	for _, c := range cases {
		t.Run(c.field, func(t *testing.T) {
			if !reflect.DeepEqual(c.got, c.want) {
				t.Errorf("sync erased the stored %s:\n got %#v\nwant %#v", c.field, c.got, c.want)
			}
		})
	}
}

func sortedCopy(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted
}

// storedRowFor is storedRow moved to another provider and id. Every user-set
// field differs from what a sync writes for a new model (enabled, priority 100,
// guessed costs, no short name or aliases), so a dropped carry-over shows.
func storedRowFor(provider, id string) Model {
	row := storedRow()
	row.Provider = provider
	row.ID = id
	return row
}

func TestAnthropicSyncKeepsUserSetFieldsAndTakesTheApiNameAndContext(t *testing.T) {
	stored := storedRowFor("anthropic", "claude-fable-5-1")
	after := runSyncAgainstStoredRow(t, syncCallSiteCase{
		stored:   stored,
		endpoint: &anthropicModelsEndpoint,
		answer: `{"data":[{"id":"claude-fable-5-1","display_name":"Claude Fable 5.1 (renamed upstream)",
			"max_input_tokens":1000000,"type":"model"}],"has_more":false}`,
		run: func(s *Store) (*SyncResult, error) { return s.syncAnthropic("unused-key") },
	})

	assertUserSetFieldsSurvived(t, stored, after)
	if after.Name != "Claude Fable 5.1 (renamed upstream)" {
		t.Errorf("Name = %q, want the API's display name: Anthropic is the authority on it", after.Name)
	}
	if after.MaxTokens != 1000000 {
		t.Errorf("MaxTokens = %d, want the API's 1000000: Anthropic is the authority on it", after.MaxTokens)
	}
}

func TestGoogleSyncKeepsUserSetFieldsAndTakesTheApiNameAndContext(t *testing.T) {
	stored := storedRowFor("google", "gemini-3-pro")
	after := runSyncAgainstStoredRow(t, syncCallSiteCase{
		stored:   stored,
		endpoint: &googleModelsEndpoint,
		answer: `{"models":[{"name":"models/gemini-3-pro","displayName":"Gemini 3 Pro (renamed upstream)",
			"inputTokenLimit":2000000,"supportedGenerationMethods":["generateContent"]}]}`,
		run: func(s *Store) (*SyncResult, error) { return s.syncGoogle("unused-key") },
	})

	assertUserSetFieldsSurvived(t, stored, after)
	if after.Name != "Gemini 3 Pro (renamed upstream)" {
		t.Errorf("Name = %q, want the API's display name: Google is the authority on it", after.Name)
	}
	if after.MaxTokens != 2000000 {
		t.Errorf("MaxTokens = %d, want the API's 2000000: Google is the authority on it", after.MaxTokens)
	}
}

// TestOpenAISyncKeepsTheStoredNameAndContext is the one the helper's tests could
// not reach. OpenAI's models endpoint sends an id and no display name or context
// window, so the sync builds Name from the id and MaxTokens as zero; only
// syncOpenAI's own two carry-over lines keep the stored values.
func TestOpenAISyncKeepsTheStoredNameAndContext(t *testing.T) {
	stored := storedRowFor("openai", "gpt-6.2")
	after := runSyncAgainstStoredRow(t, syncCallSiteCase{
		stored:   stored,
		endpoint: &openaiModelsEndpoint,
		answer:   `{"data":[{"id":"gpt-6.2","created":1790000000,"owned_by":"openai"}]}`,
		run:      func(s *Store) (*SyncResult, error) { return s.syncOpenAI("unused-key") },
	})

	assertUserSetFieldsSurvived(t, stored, after)
	if after.Name != stored.Name {
		t.Errorf("Name = %q, want the stored %q: OpenAI sends no display name, so the sync must keep it",
			after.Name, stored.Name)
	}
	if after.MaxTokens != stored.MaxTokens {
		t.Errorf("MaxTokens = %d, want the stored %d: OpenAI sends no context window, so the sync must keep it",
			after.MaxTokens, stored.MaxTokens)
	}
}
