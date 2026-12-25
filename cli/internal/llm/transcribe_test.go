package llm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTranscribeNeverReplaysAudioAndRequiresACompleteReply(t *testing.T) {
	var redirected atomic.Bool
	away := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer away.Close()
	for _, body := range []string{"redirect", `{"text":"  "}`, `{"text":"broken"`, `{"text":"` + strings.Repeat("a", 64<<10) + `"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if body == "redirect" {
				http.Redirect(w, r, away.URL, http.StatusTemporaryRedirect)
				return
			}
			io.WriteString(w, body)
		}))
		c := New("server-key", "")
		c.Base = srv.URL
		c.HTTP = srv.Client()
		got, err := c.Transcribe(t.Context(), []byte("audio"), "audio/mpeg")
		srv.Close()
		if err == nil || got != "" || redirected.Load() {
			t.Fatalf("got %q, %v, redirected %v", got, err, redirected.Load())
		}
	}
}

func TestTranscribeNamesFilesByFormat(t *testing.T) {
	for typ, name := range map[string]string{"audio/mp4": "voice.m4a", "audio/wav": "voice.wav", "audio/webm": "voice.webm", "audio/mpeg": "voice.mp3", "audio/ogg": "voice.ogg"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			if h.Filename != name || h.Header.Get("Content-Type") != typ {
				t.Errorf("got %v, want %s %s", h, typ, name)
			}
			io.WriteString(w, `{"text":"hello"}`)
		}))
		c := New("server-key", "")
		c.Base = srv.URL
		got, err := c.Transcribe(t.Context(), []byte("audio"), typ)
		srv.Close()
		if err != nil || got != "hello" {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}
