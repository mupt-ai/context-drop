package messages

import (
	"encoding/base64"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func messageArgs(ctx modkit.Context, caller, body string, uploads []api.Upload) (map[string]any, error) {
	if len(uploads) > api.MaxAttachments {
		return nil, invalid("expected at most 4 attachments")
	}
	var metadata []api.Attachment
	var payload []string
	remaining := api.MaxAttachmentBytes
	for _, file := range uploads {
		name := file.Name
		if name == "" || len(name) > api.MaxNameBytes || name != strings.TrimSpace(name) ||
			name == "." || name == ".." || strings.ContainsAny(name, `/\:`) ||
			strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
			return nil, invalid("expected a plain filename of 1 to 255 bytes without paths or controls")
		}
		if file.Data == "" || len(file.Data) > base64.StdEncoding.EncodedLen(remaining) || strings.ContainsAny(file.Data, "\r\n") {
			return nil, invalid("expected nonempty base64 files totaling at most 512 KiB")
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(file.Data)
		if err != nil || len(decoded) > remaining {
			return nil, invalid("expected canonical base64 files totaling at most 512 KiB")
		}
		remaining -= len(decoded)
		metadata = append(metadata, api.Attachment{Name: name, Size: len(decoded)})
		payload = append(payload, file.Data)
	}
	// Match the legacy body before storing or comparing a keyed request.
	if len(metadata) > 0 && strings.TrimSpace(body) == "" {
		body = metadata[0].Name
	}
	args := map[string]any{"caller": caller, "invoker": ctx.Invoker().ID, "body": body}
	if len(payload) > 0 {
		args["attachments"], args["payload"] = metadata, payload
	}
	return args, nil
}

func download(ctx modkit.Context, in api.DownloadInput) (api.Upload, error) {
	caller, err := mailbox(ctx)
	if err != nil {
		return api.Upload{}, err
	}
	if !uuid.MatchString(in.ID) || in.Index < 0 || in.Index >= api.MaxAttachments {
		return api.Upload{}, invalid("expected message UUID and attachment index from 0 to 3")
	}
	rows, err := storage.Query[api.Upload](ctx, "download", map[string]any{"caller": caller, "id": in.ID, "index": in.Index})
	if err != nil {
		return api.Upload{}, err
	}
	if len(rows) == 0 {
		return api.Upload{}, &modkit.Error{Code: "not_found", Message: "attachment unavailable"}
	}
	return rows[0], nil
}
