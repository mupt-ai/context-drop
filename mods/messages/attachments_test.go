package messages_test

import (
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
)

func TestAttachmentOnlyMail(t *testing.T) {
	db := retryDatabase(t, false)
	r, _ := messageRelay(t, db, "attachments", messages.Config{})
	ada := retryClient{r, "person:ada"}
	bob := retryClient{r, "person:bob"}
	outsider := retryClient{r, "person:outsider"}
	requireCode := func(err error, code string) {
		t.Helper()
		var e *core.Error
		if !errors.As(err, &e) || e.Code != code {
			t.Fatalf("expected %s, got %v", code, err)
		}
	}
	files := []api.Upload{{Name: "first.txt", Data: "aGk="}, {Name: "second.txt", Data: "Ynll"}}
	in := api.SendInput{To: bob.id, Body: " \n\t", Attachments: files, ClientID: strings.Repeat("a", 32)}
	rows, err := api.Send(ada, in)
	if err != nil || len(rows) != 1 || rows[0].Body != "first.txt" {
		t.Fatalf("attachment-only send should store the first filename: %+v (%v)", rows, err)
	}
	id := rows[0].ID
	replayInput := map[string]any{"to": in.To, "attachments": files, "client_id": in.ClientID}
	for _, body := range []string{"", "first.txt"} {
		if body != "" {
			replayInput["body"] = body
		}
		replay, err := modkit.Invoke[[]api.Message](ada, api.SendMethod, replayInput)
		if err != nil || len(replay) != 1 || replay[0].ID != id {
			t.Fatalf("expected same message for %q body: %+v (%v)", body, replay, err)
		}
	}
	changed := in
	changed.Body = "first.txt " // Nonblank text must not be trimmed for replay.
	_, err = api.Send(ada, changed)
	requireCode(err, "conflict")
	changed = in
	changed.Attachments = []api.Upload{{Name: "first.txt", Data: "eW8="}, files[1]}
	_, err = api.Send(ada, changed)
	requireCode(err, "conflict")

	for _, invalid := range []api.SendInput{
		{Body: " \t"},
		{Body: " \x00", Attachments: files},
		{Body: strings.Repeat(" ", api.MaxBodyBytes+1), Attachments: files},
		{Attachments: []api.Upload{{Name: "../first.txt", Data: files[0].Data}}},
		{Attachments: []api.Upload{{Name: "first.txt", Data: ""}}},
		{Attachments: []api.Upload{{Name: "first.txt", Data: "YR=="}}},
		{Attachments: []api.Upload{{Name: "first.txt", Data: base64.StdEncoding.EncodeToString(make([]byte, api.MaxAttachmentBytes+1))}}},
		{Attachments: []api.Upload{files[0], files[0], files[0], files[0], files[0]}},
	} {
		invalid.To = bob.id
		_, err := api.Send(ada, invalid)
		requireCode(err, "invalid_input")
	}
	for i, want := range files {
		got, err := api.Download(bob, api.DownloadInput{ID: id, Index: i})
		if err != nil || got != want {
			t.Fatalf("download %d: %+v (%v)", i, got, err)
		}
	}
	_, err = api.Download(outsider, api.DownloadInput{ID: id})
	requireCode(err, "not_found")
	rows, err = api.List(bob, api.ListInput{})
	wantFiles := []api.Attachment{{Name: "first.txt", Size: 2}, {Name: "second.txt", Size: 3}}
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].Body != "first.txt" ||
		!slices.Equal(rows[0].Attachments, wantFiles) || rows[0].DeliveredAt != nil || rows[0].ReadAt != nil {
		t.Fatalf("expected one durable copy without receipts after download/list: %+v (%v)", rows, err)
	}
	rows, err = api.Inbox(bob, api.ListInput{})
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].DeliveredAt == nil || rows[0].ReadAt != nil {
		t.Fatalf("recipient inbox should record delivery only: %+v (%v)", rows, err)
	}
	m, err := api.Read(bob, id)
	if err != nil || m.ID != id || m.DeliveredAt == nil || !m.DeliveredAt.Equal(*rows[0].DeliveredAt) || m.ReadAt == nil {
		t.Fatalf("read should record read and preserve delivery: %+v (%v)", m, err)
	}

	reply := api.ReplyInput{ID: id, Attachments: files[1:]}
	_, err = api.Reply(outsider, reply)
	requireCode(err, "not_found")
	answer, err := api.Reply(bob, reply)
	if err != nil || answer.ParentID != id || answer.To != ada.id || answer.Body != "second.txt" {
		t.Fatalf("attachment-only reply should go to parent sender: %+v (%v)", answer, err)
	}
}
