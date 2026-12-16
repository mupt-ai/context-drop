package persistent

import (
	"context"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

type attachmentHost struct {
	corehost.CoreHost
	fetched int
}

func (h *attachmentHost) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensionapi.File, error) {
	h.fetched++
	return extensionapi.File{Data: make([]byte, maxAttachmentBytes), Type: a.Type}, nil
}

func TestVoiceAndImagesShareTheBudgetEvenWhenTheEventUnderstatesTheSize(t *testing.T) {
	h := &attachmentHost{}
	calls := 0
	r := runner{e: &Ext{host: h, Transcribe: func(ctx context.Context, data []byte, typ string) (string, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok || typ != "audio/mpeg" {
			t.Fatal("expected a bounded audio request")
		}
		return "hello", nil
	}}}
	voice := pool.Attachment{Type: "audio/mpeg", Size: 1, Name: "note.mp3"}
	pic := pool.Attachment{Type: "image/webp", Size: 1}
	in := pool.LocalSend{Origin: &pool.Origin{}, Attachments: []pool.Attachment{pic, voice, voice, voice, voice}}
	files := attachments(in)
	images, notes := r.attached(t.Context(), job{Files: files})
	if len(files) != 4 || len(images) != 1 || calls != 1 || h.fetched != 2 || len(notes) != 3 ||
		!strings.Contains(notes[0], "hello") || !strings.Contains(notes[1], "10 MB") || !strings.Contains(notes[2], "10 MB") {
		t.Fatalf("got %d files, %d images, %d transcriptions, %d fetches, notes %v", len(files), len(images), calls, h.fetched, notes)
	}
}
