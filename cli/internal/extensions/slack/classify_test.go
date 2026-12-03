package slack

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"contextdrop.dev/context-drop/internal/llm"
)

func TestOnlyASureQuestionIsAsked(t *testing.T) {
	for _, tc := range []struct {
		p   float64
		ask bool
	}{{0.95, true}, {0.7, true}, {0.6, false}, {0.1, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"answers":[{"type":"predicate","name":"q","probability":%v}]}`, tc.p)
		}))
		m := llm.New("k", "")
		m.Base = srv.URL
		ask, err := NewClassifier(m)(context.Background(), "msg")
		srv.Close()
		if err != nil || ask != tc.ask {
			t.Errorf("probability %v: ask %v, %v; want %v", tc.p, ask, err, tc.ask)
		}
	}
	if NewClassifier(nil) != nil {
		t.Error("a classifier without a model")
	}
}
