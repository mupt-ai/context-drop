package slack

import (
	"net/url"
	"testing"
)

func TestAudioTypesAndSignatures(t *testing.T) {
	for _, tc := range []struct{ mime, name, typ, header string }{
		{"audio/x-m4a", "message.m4a", "audio/mp4", "\x00\x00\x00\x18ftypM4A mdathdlr\x00\x00\x00\x00\x00\x00\x00\x00soun"},
		{"audio/mpeg", "note.mp3", "audio/mpeg", "ID3\x04\x00\x00\x00\x00\x00\x00\xff\xfb\x90\x64"},
		{"audio/mp3", "note.mp3", "audio/mpeg", "\xff\xfb\x90\x64"},
		{"audio/x-wav", "note.wav", "audio/wav", "RIFF\x00\x00\x00\x00WAVEfmt data"},
		{"application/ogg", "note.ogg", "audio/ogg", "OggS\x00OpusHead"},
		{"audio/ogg", "note.ogg", "audio/ogg", "OggS\x00\x01vorbis"},
		{"audio/webm; codecs=opus", "note.webm", "audio/webm", "\x1a\x45\xdf\xa3webmA_OPUS"},
	} {
		for _, mime := range []string{tc.mime, "application/octet-stream"} {
			f := file{Mimetype: mime, Name: tc.name}
			if f.mediaType() != tc.typ || !audioMatches([]byte(tc.header), tc.typ) || audioMatches([]byte("<html>"), tc.typ) {
				t.Errorf("wrong type or header check for %s: %s", mime, tc.name)
			}
		}
	}
	for _, typ := range []string{"mp4", "webm"} {
		if got := (file{Subtype: "slack_audio", Mimetype: "video/" + typ}).mediaType(); got != "audio/"+typ {
			t.Errorf("a clip recorded in Slack as video/%s is %q, want audio", typ, got)
		}
	}
	if (file{Name: "bad.m4a", Mimetype: "video/mp4"}).mediaType() != "" || (file{Subtype: "slack_video", Mimetype: "video/mp4"}).mediaType() != "" ||
		audioMatches([]byte("\x00\x00\x00\x18ftypmp42mdathdlr\x00\x00\x00\x00\x00\x00\x00\x00sounhdlr\x00\x00\x00\x00\x00\x00\x00\x00vide"), "audio/mp4") ||
		audioMatches([]byte("OggS\x00theora"), "audio/ogg") || audioMatches([]byte("\x1a\x45\xdf\xa3webmV_VP9A_OPUS"), "audio/webm") {
		t.Fatal("video accepted as audio")
	}
}

func TestSlackFileHost(t *testing.T) {
	e := &Ext{}
	for _, address := range []string{
		"https://files.slack.com/file", "http://files.slack.com/file", "https://files.slack.com:443/file",
		"https://files.slack.com.example/file", "https://user@files.slack.com/file", "https://example.org/file",
	} {
		u, err := url.Parse(address)
		if err != nil || e.fileHost(u) != (address == "https://files.slack.com/file") {
			t.Errorf("unexpected decision for %q: %v", address, err)
		}
	}
}

func TestSlackFiltersFilesBeforeFetching(t *testing.T) {
	ev := event{Files: []file{
		{ID: "big", Mimetype: "audio/mp4", Size: maxFileBytes + 1},
		{ID: "long", Mimetype: "audio/mpeg", Size: 100, DurationMS: maxVoice.Milliseconds() + 1},
		{ID: "away", Mimetype: "image/webp", Size: 100, UserTeam: "T2"},
		{ID: "external", Mimetype: "audio/webm", Size: 100, External: true},
		{ID: "ok", Mimetype: "audio/mp4", Size: 100, DurationMS: maxVoice.Milliseconds()},
	}}
	e := &Ext{}
	files := e.give(&ev, "org", "agent", fileRef{Team: "T1"}, false, true)
	if len(files) != 1 || len(ev.given) != 1 || ev.given[0] != "ok" {
		t.Fatalf("gave %+v", files)
	}
}
