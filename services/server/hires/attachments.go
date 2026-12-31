package hires

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// The files a message gives a hire are bounded: how many, how large each, how large all of them, and
// how long they may take to fetch. The worker fits each image to its model's limits besides (see the worker's input.ts).
const (
	maxAttachments       = 4
	maxAttachmentBytes   = 5 << 20
	maxAttachedBytes     = 10 << 20
	maxAttachedTextBytes = 512 << 10
	maxImagePixels       = 40_000_000
	attachmentWait       = 30 * time.Second
)

// imageTypes are the types of image a hire is given.
var imageTypes = []string{"image/png", "image/jpeg"}

// imageSpec is an image as the worker is given it, with the message it came with.
type imageSpec struct {
	Data     string `json:"data"`
	MimeType string `json:"mime_type"`
	Name     string `json:"name,omitempty"`
}

// attached fetches the files a message to a hire came with, from the extension that took the message, which checks
// again that the agent may have them. It returns them as images for the worker, and a line for each it could not
// fetch, for the message, so that no file is left out without a word. Neither has an address the file was
// fetched from: the extension keeps that.
func (e *Ext) attached(ctx context.Context, org, agent string, j job) (images []imageSpec, notes []string) {
	ctx, cancel := context.WithTimeout(ctx, attachmentWait)
	defer cancel()
	imageTotal, textTotal := 0, 0
	for _, a := range j.Files {
		name := a.Name
		if name == "" {
			name = "a file"
		}
		failed := func(why string) {
			notes = append(notes, fmt.Sprintf("[A file it came with could not be opened: %s (%s). Ask them for what you need from it as text.]", name, why))
		}
		f, err := e.host.Attachment(ctx, org, agent, a)
		switch {
		case err != nil:
			failed(err.Error())
		case a.Source == "website" && f.Type == "text/plain":
			if textTotal+len(f.Data) > maxAttachedTextBytes {
				failed(fmt.Sprintf("plain text attachments may come to %d KB at most for the model", maxAttachedTextBytes>>10))
				continue
			}
			textTotal += len(f.Data)
			notes = append(notes, fmt.Sprintf("[Attachment %q]\n%s", name, f.Data))
		case !slices.Contains(imageTypes, f.Type):
			if a.Source == "website" {
				failed("only plain text, PNG, and JPEG files are opened")
			} else {
				failed("only PNG and JPEG images are opened")
			}
		case a.Source != "website" && len(f.Data) > maxAttachmentBytes:
			failed(fmt.Sprintf("it is larger than %d MB", maxAttachmentBytes>>20))
		case imageTotal+len(f.Data) > maxAttachedBytes:
			failed(fmt.Sprintf("a message's images may come to %d MB at most", maxAttachedBytes>>20))
		default:
			if a.Source == "website" {
				cfg, format, err := image.DecodeConfig(bytes.NewReader(f.Data))
				if err != nil || "image/"+format != f.Type {
					failed("only readable PNG and JPEG images are opened")
					continue
				}
				if int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
					failed("it is larger than 40 megapixels")
					continue
				}
			}
			imageTotal += len(f.Data)
			images = append(images, imageSpec{Data: base64.StdEncoding.EncodeToString(f.Data), MimeType: f.Type, Name: a.Name})
		}
	}
	return images, notes
}

// withNotes is a message's text with what is said of the files that could not be opened.
func withNotes(text string, notes []string) string {
	if len(notes) == 0 {
		return text
	}
	return text + "\n\n" + strings.Join(notes, "\n")
}

// attachments are the files a message to a hire keeps for its server to fetch: those from a person,
// through the server, and no more than it fetches. The extension that took the message gives no more, and tells
// the agent of the rest in the message's text.
func attachments(in agentapi.LocalSend) []agentapi.Attachment {
	if in.Origin == nil || (strings.TrimSpace(in.ReplyTo) != "" && !(in.Origin.Human && strings.HasPrefix(in.ReplyTo, "web:"))) || len(in.Attachments) == 0 {
		return nil
	}
	return in.Attachments[:min(len(in.Attachments), maxAttachments)]
}
