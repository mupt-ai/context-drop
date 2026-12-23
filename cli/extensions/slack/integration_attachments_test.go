package slack_test

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/llm"
)

// 100 ms of silent mono AAC, made with ffmpeg -f lavfi -i anullsrc=r=16000:cl=mono -t 0.1 silence.m4a
//
//go:embed testdata/silence.m4a
var clip []byte

func voice(t *testing.T, agents *hires.Ext, status int) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer server-key" {
			t.Errorf("unexpected transcription request %s %s %v", r.Method, r.URL, r.Header)
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil || !bytes.Equal(data, clip) || h.Filename != "voice.m4a" || h.Header.Get("Content-Type") != "audio/mp4" ||
			r.FormValue("model") != "gpt-transcribe" || len(r.MultipartForm.Value) != 1 || len(r.MultipartForm.File) != 1 {
			t.Errorf("unexpected multipart upload: %v %v, %d bytes, %v", h, r.MultipartForm.Value, len(data), err)
		}
		w.WriteHeader(status)
		if status != http.StatusOK {
			io.WriteString(w, "private provider error: server-key")
			return
		}
		io.WriteString(w, `{"text":" Check the build.\nIs it ready? "}`)
	}))
	t.Cleanup(api.Close)
	client := llm.New("server-key", "chat-model")
	client.Base = api.URL + "/v1"
	agents.Transcribe = client.Transcribe
	return &calls
}

func clipInfo(f map[string]any) { f["duration_ms"] = 100 }

func clipEvent(ts string) map[string]any {
	return map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "channel": "D0000ALX",
		"channel_type": "im", "ts": ts, "files": []any{shot("FVOICE", "private.m4a", "audio/mp4", len(clip))}}
}

func wantVoice(t *testing.T, got workerTurn) {
	t.Helper()
	toldNoSecrets(t, got.Text)
	if !strings.Contains(got.Text, "[Voice message transcript from private.m4a]\n> Check the build.\n> Is it ready?") ||
		strings.Contains(got.Text, "server-key") || strings.Contains(got.Text, base64.StdEncoding.EncodeToString(clip)) || strings.Contains(got.Text, "ftypM4A") {
		t.Fatalf("want only the labeled transcript alongside the message, got %q", got.Text)
	}
}

func TestVoiceMessageFromABotDM(t *testing.T) {
	agents := newAgents(t, "")
	calls := voice(t, agents, http.StatusOK)
	o := staffedOrg(t, agents)
	o.ops(t)
	app := o.ownBot(t, "ops")
	w := fakeWorkerOf(t, agents)
	// This clip has a duration on the signed event and only url_private on files.info.
	o.upload("FVOICE", "D0000ALX", "audio/x-m4a", len(clip), fakeDownload{Body: clip}, func(f map[string]any) {
		f["url_private"] = f["url_private_download"]
		delete(f, "url_private_download")
	})
	recorded := func(f map[string]any) { f["mimetype"], f["subtype"] = "video/mp4", "slack_audio" }
	dm := func(i int, change ...func(map[string]any)) workerTurn {
		ts := slackTS(i)
		ev := clipEvent(ts)
		for _, c := range append(change, clipInfo) {
			c(ev["files"].([]any)[0].(map[string]any))
		}
		o.botEvent(t, app, "own-signing", fmt.Sprintf("E%d", i), ev)
		return turnOf(t, w, "ts: "+ts)
	}
	got := dm(1)
	wantVoice(t, got)
	if len(got.Images) != 0 || calls.Load() != 1 {
		t.Fatalf("got %d images and %d transcriptions", len(got.Images), calls.Load())
	}
	for _, auth := range [][]string{o.slack.auths("files.info"), o.fetched()} {
		if len(auth) != 1 || auth[0] != "Bearer xoxb-own" {
			t.Fatalf("want the receiving bot's token, got %v", auth)
		}
	}
	// Slack gives a clip recorded in it a video type.
	o.upload("FVOICE", "D0000ALX", "video/mp4", len(clip), fakeDownload{Body: clip}, clipInfo, recorded)
	wantVoice(t, dm(2, recorded))
	o.slack.mu.Lock()
	o.slack.noFiles = "xoxb-own"
	o.slack.mu.Unlock()
	got = dm(3)
	if !strings.Contains(got.Text, "approved again in Slack") || !bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0].Outdated ||
		calls.Load() != 2 || len(o.fetched()) != 2 {
		t.Fatalf("missing files:read should prompt for reapproval without fetching: %q", got.Text)
	}
}

func TestFilesInFollowedSlackThreads(t *testing.T) {
	for _, bot := range []bool{true, false} {
		t.Run(fmt.Sprintf("ownBot=%v", bot), func(t *testing.T) {
			agents := newAgents(t, "")
			calls := voice(t, agents, http.StatusOK)
			o := staffedOrg(t, agents)
			o.ops(t)
			w := fakeWorkerOf(t, agents)
			app, token := "", "Bearer xoxb-secret"
			if bot {
				app, token = o.ownBot(t, "ops"), "Bearer xoxb-own"
			}
			const channel = "C0000DEP"
			o.upload("FVOICE", channel, "audio/mp4", len(clip), fakeDownload{Body: clip}, clipInfo)
			var animation bytes.Buffer
			frame := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White})
			if err := gif.EncodeAll(&animation, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{1, 1}}); err != nil {
				t.Fatal(err)
			}
			const webp = "UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA=="
			still, err := base64.StdEncoding.DecodeString(webp)
			if err != nil {
				t.Fatal(err)
			}
			o.upload("FGIF", channel, "image/gif", animation.Len(), fakeDownload{Body: animation.Bytes()})
			o.upload("FWEB", channel, "image/webp", len(still), fakeDownload{Body: still})
			root := slackTS(1)
			post := func(i int, text string) workerTurn {
				ts := slackTS(i)
				ev := clipEvent(ts)
				ev["channel"], ev["channel_type"], ev["text"] = channel, "channel", text
				if i == 1 {
					ts, ev["ts"] = root, root
				} else {
					ev["thread_ts"] = root
					ev["files"] = append(ev["files"].([]any), shot("FGIF", "two.gif", "image/gif", animation.Len()), shot("FWEB", "one.webp", "image/webp", len(still)))
				}
				id := fmt.Sprintf("E%d", i)
				if bot {
					if strings.Contains(text, "<@U0000BOT") {
						ev["type"] = "app_mention"
					}
					o.botEvent(t, app, "own-signing", id, ev)
				} else {
					o.slackEvent(t, id, ev)
				}
				return turnOf(t, w, "ts: "+ts)
			}
			wantVoice(t, post(1, "<@U0000BOT> listen"))
			waitFor(t, "the agent to join the thread", func() bool { return len(o.posts()) == 1 })
			got := post(2, "here are the files")
			wantVoice(t, got)
			if !strings.Contains(got.Text, "here are the files") || len(got.Images) != 2 || got.Images[0].MimeType != "image/png" ||
				got.Images[1].MimeType != "image/webp" || got.Images[1].Data != webp {
				t.Fatalf("want the GIF's first frame and a WebP: %+v", got)
			}
			data, err := base64.StdEncoding.DecodeString(got.Images[0].Data)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := png.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			got = post(3, "<@U0000BOT|Ops> please check")
			wantVoice(t, got)
			if len(got.Images) != 2 || (bot && !strings.Contains(got.Text, "@Ops please check")) {
				t.Fatalf("labeled mention lost its files or name: %+v", got)
			}
			got = post(4, "<@U0000BOB|Bob> just for you")
			if len(got.Images) != 0 || !strings.Contains(got.Text, "which you can't open") || calls.Load() != 3 {
				t.Fatalf("a reply to someone else gave files or lost its note: %+v", got)
			}
			for _, auth := range [][]string{o.slack.auths("files.info"), o.fetched()} {
				if len(auth) != 7 {
					t.Fatalf("asked for %d files, want seven", len(auth))
				}
				for _, a := range auth {
					if a != token {
						t.Fatalf("asked for file as %q, want %q", a, token)
					}
				}
			}
		})
	}
}

// Voice messages that come while the hire works on another join that turn through the same checks and transcription as
// one with a turn of its own. The worker gets one of them for each time it asks, so that several don't use up its
// wait, and one it asks for again is checked again.
func TestVoiceMessagesJoinARunningTurn(t *testing.T) {
	agents := newAgents(t, "")
	calls := voice(t, agents, http.StatusOK)
	type turn struct{ ID, API, Org, Token string }
	turns, release := make(chan turn, 1), make(chan struct{})
	rest, err := url.Parse(agents.Worker)
	if err != nil {
		t.Fatal(err)
	}
	others := httputil.NewSingleHostReverseProxy(rest)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/turn" {
			others.ServeHTTP(w, r)
			return
		}
		var in turn
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		select {
		case turns <- in:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		io.WriteString(w, `{"failed":""}`)
	}))
	t.Cleanup(worker.Close)
	t.Cleanup(func() { close(release) })
	agents.Worker = worker.URL
	o := staffedOrg(t, agents)
	o.ops(t)
	o.upload("FVOICE", "D0000ALX", "audio/mp4", len(clip), fakeDownload{Body: clip}, clipInfo)
	o.dm(t, "E1", "a long task", slackTS(1))
	var running turn
	select {
	case running = <-turns:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never started")
	}
	type message struct {
		ID, Text string
		Images   []workerImage
	}
	ask := func(have ...string) []message {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"turn": running.ID, "have": have})
		req, _ := http.NewRequest("POST", running.API+"/v1/"+running.Org+"/agents/steer", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+running.Token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		var out struct{ Messages []message }
		if err != nil || res.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("steer answered %s %q, %v", res.Status, raw, err)
		}
		return out.Messages
	}
	joins := func(have ...string) message {
		t.Helper()
		var got []message
		waitFor(t, "a voice message to join the turn", func() bool { got = ask(have...); return len(got) > 0 })
		if len(got) != 1 || len(got[0].Images) != 0 {
			t.Fatalf("want one message at a time and no images, got %+v", got)
		}
		return got[0]
	}
	first, second := slackTS(2), slackTS(3)
	o.slackEvent(t, "E2", clipEvent(first))
	one := joins()
	o.slackEvent(t, "E3", clipEvent(second))
	two := joins(one.ID)
	for ts, m := range map[string]message{first: one, second: two} {
		wantVoice(t, workerTurn{Text: m.Text})
		if !strings.Contains(m.Text, "ts: "+ts) {
			t.Fatalf("want the message sent at %s, got %q", ts, m.Text)
		}
	}
	if again := joins(); again.ID != one.ID || calls.Load() != 3 {
		t.Fatalf("asked with neither, it got %q after %d transcriptions, want the first alone", again.Text, calls.Load())
	}
	restrict(t, o.c)
	denied := joins()
	if denied.ID != one.ID || !strings.Contains(denied.Text, "may no longer reach you there") || strings.Contains(denied.Text, "Voice message transcript") ||
		calls.Load() != 3 || len(o.fetched()) != 3 {
		t.Fatalf("a recording was opened after its sender lost access: %q, %d transcriptions, %d downloads", denied.Text, calls.Load(), len(o.fetched()))
	}
}

func TestVoiceMessageFallback(t *testing.T) {
	agents := newAgents(t, "")
	calls := voice(t, agents, http.StatusBadGateway)
	o := staffedOrg(t, agents)
	o.ops(t)
	w := fakeWorkerOf(t, agents)
	var foreign atomic.Int32
	away := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreign.Add(1) }))
	t.Cleanup(away.Close)
	for i, tc := range []struct {
		change   func(map[string]any)
		download fakeDownload
		why      string
	}{
		{func(f map[string]any) { f["url_private_download"] = away.URL }, fakeDownload{}, "no address"},
		{nil, fakeDownload{Status: http.StatusTemporaryRedirect, Location: away.URL}, "Slack would not give it"},
		{nil, fakeDownload{Body: []byte("<html>sign in</html>")}, "not a supported audio"},
		{nil, fakeDownload{Body: append(bytes.Clone(clip), make([]byte, 5<<20)...)}, "larger than 5 MB"},
		{func(f map[string]any) { f["size"] = 6 << 20 }, fakeDownload{}, "larger than 5 MB"},
		{func(f map[string]any) { f["duration_ms"] = 300001 }, fakeDownload{}, "five minutes"},
		{func(f map[string]any) { delete(f, "duration_ms") }, fakeDownload{}, "five minutes"},
		{func(f map[string]any) { f["user"] = "U0000BOB" }, fakeDownload{}, "not a file this message"},
		{func(f map[string]any) { f["source_team"] = "T2" }, fakeDownload{}, "not a file this message"},
		{func(f map[string]any) { f["is_external"] = true }, fakeDownload{}, "not a file this message"},
		{func(f map[string]any) { f["id"] = "FOTHER" }, fakeDownload{}, "not a file this message"},
		{func(f map[string]any) { f["mimetype"] = "video/mp4" }, fakeDownload{}, "not a file this message"},
		{nil, fakeDownload{Body: clip}, "could not be transcribed"},
	} {
		o.upload("FVOICE", "D0000ALX", "audio/mp4", len(clip), tc.download, func(f map[string]any) {
			clipInfo(f)
			if tc.change != nil {
				tc.change(f)
			}
		})
		ts := slackTS(i)
		ev := clipEvent(ts)
		ev["text"] = "can you hear this?"
		o.slackEvent(t, fmt.Sprintf("E%d", i), ev)
		got := turnOf(t, w, "ts: "+ts)
		toldNoSecrets(t, got.Text)
		if !strings.Contains(got.Text, "can you hear this?") || !strings.Contains(got.Text, "could not be opened: private.m4a") ||
			!strings.Contains(got.Text, tc.why) || strings.Contains(got.Text, "server-key") || strings.Contains(got.Text, "Voice message transcript") || len(got.Images) != 0 {
			t.Fatalf("%d: want a safe fallback with %q, got %+v", i, tc.why, got)
		}
	}
	if foreign.Load() != 0 || calls.Load() != 1 || len(o.fetched()) != 4 {
		t.Fatalf("foreign requests %d, transcriptions %d, downloads %d", foreign.Load(), calls.Load(), len(o.fetched()))
	}
}

func TestNoTranscriberDoesNotFetchAudio(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.ops(t)
	ts := slackTS(1)
	o.slackEvent(t, "E1", clipEvent(ts))
	got := turnOf(t, fakeWorkerOf(t, agents), "ts: "+ts)
	if !strings.Contains(got.Text, "private.m4a (voice transcription is unavailable)") || len(o.slack.auths("files.info")) != 0 {
		t.Fatalf("without a transcriber: %q", got.Text)
	}
}

func TestNoFilesFromOtherWorkspacesOverhearingOrUnlinkedPeople(t *testing.T) {
	agents := newAgents(t, "")
	calls := voice(t, agents, http.StatusOK)
	o := staffedOrg(t, agents)
	prompt := "Watch builds"
	o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	o.ext.Relevant = func(context.Context, extensionapi.Listener, string) (bool, string, error) { return true, "", nil }
	w := fakeWorkerOf(t, agents)
	root := slackTS(1)
	for i := 1; i <= 5; i++ {
		ts := slackTS(i)
		ev := clipEvent(ts)
		ev["files"] = append(ev["files"].([]any), shot("FWEB", "picture.webp", "image/webp", 32))
		switch i {
		case 1, 2:
			ev["channel"], ev["channel_type"], ev["text"] = "C0000DEP", "channel", "check the build"
			if i == 1 {
				ts, ev["ts"] = root, root
			} else {
				ev["thread_ts"] = root
			}
		case 3:
			ev["user_team"] = "T2"
		case 5:
			restrict(t, o.c)
		}
		o.botEventFrom(t, app, "own-signing", map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app,
			"event_id": fmt.Sprintf("E%d", i), "is_ext_shared_channel": i == 4, "event": ev})
		if i == 5 {
			waitFor(t, "the unlinked person's notice", func() bool {
				for _, p := range o.posts() {
					if strings.Contains(fmt.Sprint(p["text"]), "aren't linked") {
						return true
					}
				}
				return false
			})
			break
		}
		got := turnOf(t, w, "ts: "+ts)
		if !strings.Contains(got.Text, "which you can't open") || len(got.Images) != 0 {
			t.Fatalf("want the note alone: %+v", got)
		}
	}
	if len(w.Given()) != 4 || len(o.slack.auths("files.info"))+len(o.fetched()) != 0 || calls.Load() != 0 {
		t.Fatal("a private attachment was accessed or an unlinked person's message got through")
	}
}
