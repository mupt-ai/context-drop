package hires

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// The files a message gives a hire are bounded: how many, how large each, how large all of them, and
// how long they may take to fetch. The worker fits each image to its model's limits besides (see the worker's session.ts).
const (
	maxAttachments     = 4
	maxAttachmentBytes = 5 << 20
	maxAttachedBytes   = 10 << 20
	attachmentWait     = 30 * time.Second
)

// imageTypes are the types of image a hire is given.
var imageTypes = []string{"image/png", "image/jpeg", "image/webp"}

// imageSpec is an image as the worker is given it, with the message it came with.
type imageSpec struct {
	Data     string `json:"data"`
	MimeType string `json:"mime_type"`
	Name     string `json:"name,omitempty"`
}

// attached fetches the files a message came with, from the extension that took the message, which checks again
// that the agent may have them. The worker receives images, transcripts and notes for files we could
// not open. Audio bytes never enter the worker request or conversation log.
func (r *runner) attached(ctx context.Context, j job) (images []imageSpec, notes []string) {
	return r.e.attached(ctx, r.org, r.id(), j)
}

// attached fetches the files a message to a hire came with (see runner.attached).
func (e *Ext) attached(ctx context.Context, org, agent string, j job) (images []imageSpec, notes []string) {
	ctx, cancel := context.WithTimeout(ctx, attachmentWait)
	defer cancel()
	total := 0
	for _, a := range j.Files {
		name := a.Name
		if name == "" {
			name = "a file"
		}
		failed := func(why string) {
			notes = append(notes, fmt.Sprintf("[A file it came with could not be opened: %s (%s). Ask them for what you need from it as text.]", name, why))
		}
		audio := strings.HasPrefix(a.Type, "audio/")
		if audio && e.Transcribe == nil {
			failed("voice transcription is unavailable")
			continue
		}
		if a.Size > int64(maxAttachedBytes-total) {
			failed(fmt.Sprintf("a message's files may come to %d MB at most", maxAttachedBytes>>20))
			continue
		}
		f, err := e.host.Attachment(ctx, org, agent, a)
		switch {
		case err != nil:
			failed(err.Error())
		case audio && f.Type != a.Type || !audio && !isImage(f.Type):
			failed("unexpected file type")
		case len(f.Data) > maxAttachmentBytes:
			failed(fmt.Sprintf("it is larger than %d MB", maxAttachmentBytes>>20))
		case total+len(f.Data) > maxAttachedBytes:
			failed(fmt.Sprintf("a message's files may come to %d MB at most", maxAttachedBytes>>20))
		case audio:
			total += len(f.Data)
			text, err := e.Transcribe(ctx, f.Data, f.Type)
			text = strings.TrimSpace(text)
			if err != nil || text == "" {
				failed("the voice message could not be transcribed")
				continue
			}
			notes = append(notes, fmt.Sprintf("[Voice message transcript from %s]\n> %s", name, strings.ReplaceAll(text, "\n", "\n> ")))
		default:
			total += len(f.Data)
			images = append(images, imageSpec{Data: base64.StdEncoding.EncodeToString(f.Data), MimeType: f.Type, Name: a.Name})
		}
	}
	return images, notes
}

func isImage(t string) bool {
	for _, it := range imageTypes {
		if t == it {
			return true
		}
	}
	return false
}

// attachments are the files a message to a hire keeps for its server to fetch: those from a person,
// through the server, and no more than it fetches. The extension that took the message gives no more, and tells
// the agent of the rest in the message's text.
func attachments(in pool.LocalSend) []pool.Attachment {
	if in.Origin == nil || strings.TrimSpace(in.ReplyTo) != "" || len(in.Attachments) == 0 {
		return nil
	}
	return in.Attachments[:min(len(in.Attachments), maxAttachments)]
}
