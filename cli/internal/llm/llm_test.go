package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompleteSendsTheModelAndReturnsTheReply(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/chat/completions" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ASK"}}]}`))
	}))
	defer srv.Close()
	c := New("k", "")
	c.Base = srv.URL
	out, err := c.Complete(context.Background(), "sys", "hi")
	if err != nil || out != "ASK" || got["model"] != DefaultModel {
		t.Fatalf("got %q, %v, body %v", out, err, got)
	}
	if New("", "m") != nil {
		t.Fatal("a client without a key")
	}
}

func TestDecideAsksThePredicateAndReturnsItsProbability(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/decisions" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"answers":[{"type":"predicate","name":"q","probability":0.92}]}`))
	}))
	defer srv.Close()
	c := New("k", "some-chat-model")
	c.Base = srv.URL
	p, err := c.Decide(context.Background(), "how far along?", "is a question")
	if err != nil || p != 0.92 {
		t.Fatalf("got %v, %v", p, err)
	}
	q := got["questions"].([]any)[0].(map[string]any)
	if got["model"] != DecisionModel || got["input"] != "how far along?" || q["type"] != "predicate" || q["instructions"] != "is a question" {
		t.Fatalf("body %v", got)
	}
}

func TestDecideFailsOnARefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"answers":[{"type":"refusal","name":"q"}]}`))
	}))
	defer srv.Close()
	c := New("k", "")
	c.Base = srv.URL
	if _, err := c.Decide(context.Background(), "x", "y"); err == nil {
		t.Fatal("a refusal read as an answer")
	}
}
