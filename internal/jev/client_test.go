package jev

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func choiceRequest() Request {
	return Request{
		ID:           "D1/test",
		Stage:        "D1",
		Kind:         KindChoice,
		Instructions: "pick one",
		Criteria: []Criterion{
			{Key: "a", Description: "first", Prior: 0.6},
			{Key: "b", Description: "second", Prior: 0.4},
		},
	}
}

func answerServer(t *testing.T, calls *atomic.Int32, failFirst int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n <= failFirst {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req wireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if len(req.Questions) != 1 {
			t.Errorf("questions = %d, want 1", len(req.Questions))
		}
		answers := map[string]wireAnswer{}
		for key := range req.Questions {
			answers[key] = wireAnswer{
				Type:          KindChoice,
				Choice:        "b",
				Confidence:    0.9,
				Probabilities: map[string]float64{"a": 1, "b": 3},
			}
		}
		_ = json.NewEncoder(w).Encode(wireResponse{
			Model:   "test",
			Answers: answers,
			Usage:   wireUsage{InputTokens: 10, OutputTokens: 2},
		})
	}))
}

// TestAskParsesWireAnswer covers the happy path that previously had no test
// at all: probabilities are normalised over the criteria and usage is
// accounted once.
func TestAskParsesWireAnswer(t *testing.T) {
	var calls atomic.Int32
	srv := answerServer(t, &calls, 0)
	defer srv.Close()
	c := New(Options{Endpoint: srv.URL, NoCache: true})
	d, err := c.Ask(context.Background(), choiceRequest())
	if err != nil {
		t.Fatal(err)
	}
	if d.Source != SourceJev || d.Winner() != "b" {
		t.Errorf("source/winner = %q/%q, want jev/b", d.Source, d.Winner())
	}
	if got := d.P("a") + d.P("b"); math.Abs(got-1) > 1e-9 {
		t.Errorf("probabilities sum to %v, want 1", got)
	}
	if math.Abs(d.P("b")-0.75) > 1e-9 {
		t.Errorf("P(b) = %v, want 0.75", d.P("b"))
	}
	if st := c.Stats(); st.Calls != 1 || st.InputTokens != 10 || st.OutputTokens != 2 {
		t.Errorf("stats = %+v, want one call with 10/2 tokens", st)
	}
}

// TestAskRetriesTransientFailureWithoutDoubleCounting: a 500 then a success
// is one billed call, not two.
func TestAskRetriesTransientFailureWithoutDoubleCounting(t *testing.T) {
	var calls atomic.Int32
	srv := answerServer(t, &calls, 1)
	defer srv.Close()
	c := New(Options{Endpoint: srv.URL, NoCache: true})
	d, err := c.Ask(context.Background(), choiceRequest())
	if err != nil {
		t.Fatal(err)
	}
	if d.Source != SourceJev {
		t.Errorf("source = %q, want jev after retry", d.Source)
	}
	if calls.Load() != 2 {
		t.Errorf("HTTP calls = %d, want 2", calls.Load())
	}
	if st := c.Stats(); st.Calls != 1 || st.InputTokens != 10 {
		t.Errorf("stats = %+v, want the retry billed once", st)
	}
}

// TestAskFallsBackToPriorWhenOracleFails: an unreachable oracle degrades to
// the analysis prior with the reason recorded, never to an error or a
// fabricated winner.
func TestAskFallsBackToPriorWhenOracleFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	c := New(Options{Endpoint: srv.URL, NoCache: true, MaxRetries: -1})
	d, err := c.Ask(context.Background(), choiceRequest())
	if err != nil {
		t.Fatal(err)
	}
	if d.Source != SourcePrior || d.SkipReason == "" {
		t.Errorf("source/reason = %q/%q, want prior with a reason", d.Source, d.SkipReason)
	}
	if st := c.Stats(); st.Failed != 1 {
		t.Errorf("failed = %d, want 1", st.Failed)
	}
}

// TestAskOfflineUsesPrior: offline mode never touches the wire.
func TestAskOfflineUsesPrior(t *testing.T) {
	c := New(Options{Offline: true, NoCache: true})
	d, err := c.Ask(context.Background(), choiceRequest())
	if err != nil {
		t.Fatal(err)
	}
	if d.Source != SourcePrior {
		t.Errorf("source = %q, want prior", d.Source)
	}
}

// TestNormalizeProbabilitiesDropsUnknownKeys: keys outside the criteria and
// non-positive masses never reach the decision.
func TestNormalizeProbabilitiesDropsUnknownKeys(t *testing.T) {
	got := normalizeProbabilities(
		map[string]float64{"a": 2, "b": -1, "zzz": 100},
		[]string{"a", "b"}, nil)
	if _, ok := got["zzz"]; ok {
		t.Errorf("unknown key survived: %v", got)
	}
	if math.Abs(got["a"]-1) > 1e-9 || got["b"] != 0 {
		t.Errorf("probabilities = %v, want a=1 b=0", got)
	}
}
