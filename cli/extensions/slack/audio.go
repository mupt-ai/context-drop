package slack

import (
	"bytes"
	"errors"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

const maxVoice = 5 * time.Minute

var (
	errDuration = errors.New("Slack must report a recording of at most five minutes")
	errNotAudio = errors.New("it is not a supported audio recording")
)

// mediaType normalizes the event and files.info independently. Slack may give a
// clip recorded in it a video type, and says it is audio in its subtype. Never
// treat any other declared video as a voice message just because it shares a container.
func (f file) mediaType() string {
	typ, _, err := mime.ParseMediaType(f.Mimetype)
	if err != nil && f.Mimetype != "" {
		return ""
	}
	if f.Subtype == "slack_audio" && (typ == "video/mp4" || typ == "video/webm") {
		typ = "audio/" + strings.TrimPrefix(typ, "video/")
	}
	switch typ {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return typ
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "audio/x-mp4":
		return "audio/mp4"
	case "audio/mpeg", "audio/mp3", "audio/x-mp3":
		return "audio/mpeg"
	case "audio/wav", "audio/wave", "audio/x-wav", "audio/vnd.wave":
		return "audio/wav"
	case "audio/ogg", "audio/opus", "application/ogg":
		return "audio/ogg"
	case "audio/webm":
		return typ
	case "", "application/octet-stream":
		switch strings.ToLower(path.Ext(f.Name)) {
		case ".m4a":
			return "audio/mp4"
		case ".mp3":
			return "audio/mpeg"
		case ".wav":
			return "audio/wav"
		case ".ogg", ".opus":
			return "audio/ogg"
		case ".webm":
			return "audio/webm"
		}
	}
	return ""
}

// audioMatches checks the container signature before sending any data off
// server. Go sniffs MP4 and WebM as video even for audio-only recordings, and
// MPEG audio without an ID3 tag as binary. Check for an audio track as well.
func audioMatches(data []byte, typ string) bool {
	has := func(s string) bool { return bytes.Contains(data, []byte(s)) }
	switch typ {
	case "audio/mp4":
		// The handler type follows the version, flags and pre-defined field.
		return len(data) >= 16 && string(data[4:8]) == "ftyp" && has("mdat") &&
			has("hdlr\x00\x00\x00\x00\x00\x00\x00\x00soun") && !has("hdlr\x00\x00\x00\x00\x00\x00\x00\x00vide")
	case "audio/mpeg":
		// Skip the optional ID3v2 tag using its four 7-bit length bytes.
		if len(data) >= 10 && string(data[:3]) == "ID3" {
			size := 0
			for _, b := range data[6:10] {
				if b > 127 {
					return false
				}
				size = size<<7 | int(b)
			}
			if size > len(data)-10 {
				return false
			}
			data = data[10+size:]
		}
		return len(data) >= 4 && data[0] == 0xff && data[1]&0xe6 == 0xe2
	case "audio/wav":
		return http.DetectContentType(data) == "audio/wave" && has("fmt ") && has("data")
	case "audio/ogg":
		return bytes.HasPrefix(data, []byte("OggS\x00")) && (has("OpusHead") || has("\x01vorbis")) && !has("\x80theora")
	case "audio/webm":
		return http.DetectContentType(data) == "video/webm" && has("webm") &&
			(has("A_OPUS") || has("A_VORBIS")) && !has("V_VP8") && !has("V_VP9") && !has("V_AV1")
	}
	return false
}
