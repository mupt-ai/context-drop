// Package files stores immutable attachments in the organization's database.
package files

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/files/api"
	groups "contextdrop.dev/context-drop/mods/groups/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Private file attachments",
		Requires:    map[string]string{storage.Name: "1.1.0", groups.Name: "1.0.0"},
		Permissions: []string{storage.QueryMethod, groups.ExpandMethod, groups.AccessMethod},
		Methods: map[string]modkit.Method{
			"upload":   modkit.Handle("Upload 1 to 524288 bytes as standard base64 to a typed identity or group:<uuid>", upload),
			"get":      modkit.Handle("Read attachment metadata", get),
			"download": modkit.Handle("Download metadata and standard base64 data", download),
			"delete":   modkit.Handle("Delete an attachment you uploaded", remove),
		},
	}
}

func invalid(message string) error { return &modkit.Error{Code: "invalid_input", Message: message} }
func unavailable() error           { return &modkit.Error{Code: "not_found", Message: "attachment unavailable"} }

func caller(ctx modkit.Context) (string, error) {
	id := ctx.Caller()
	if id.Provider || id.Namespace != ctx.Self().Namespace || !groups.ValidIdentity(id.ID) {
		return "", &modkit.Error{Code: "denied", Message: "organization identity required"}
	}
	return id.ID, nil
}

func decode(data string) ([]byte, error) {
	if data == "" || len(data) > base64.StdEncoding.EncodedLen(api.MaxBytes) || strings.ContainsAny(data, "\r\n") {
		return nil, invalid("expected standard base64 for 1 to 524288 bytes")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil || len(b) > api.MaxBytes {
		return nil, invalid("expected standard base64 for 1 to 524288 bytes")
	}
	return b, nil
}

func one[T any](ctx modkit.Context, op string, args any) (T, error) {
	var zero T
	rows, err := storage.Query[T](ctx, op, args)
	if err != nil {
		return zero, err
	}
	if len(rows) != 1 {
		return zero, unavailable()
	}
	return rows[0], nil
}

func upload(ctx modkit.Context, in api.UploadInput) (api.File, error) {
	owner, err := caller(ctx)
	if err != nil {
		return api.File{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || name == "." || name == ".." || len(name) > api.MaxNameBytes || strings.ContainsAny(name, "/\\") || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 {
		return api.File{}, invalid("expected a filename of 1 to 255 bytes without path separators or controls")
	}
	b, err := decode(in.Data)
	if err != nil {
		return api.File{}, err
	}
	readers := []string{in.To}
	if !groups.ValidIdentity(in.To) {
		readers, err = groups.Resolve(ctx, in.To)
		if err != nil {
			return api.File{}, err
		}
	}
	return one[api.File](ctx, "upload", map[string]any{
		"caller": owner, "name": name, "to": in.To, "readers": readers,
		"data": in.Data, "sha256": fmt.Sprintf("%x", sha256.Sum256(b)),
	})
}

func lookup(ctx modkit.Context, op string, in api.ByID) (api.File, error) {
	who, err := caller(ctx)
	if err != nil {
		return api.File{}, err
	}
	if !groups.ValidID(in.ID) {
		return api.File{}, invalid("expected attachment UUID")
	}
	file, err := one[api.File](ctx, op, map[string]string{"caller": who, "id": in.ID})
	if err != nil {
		return api.File{}, err
	}
	// SQL checks ownership or the original audience. Check current membership
	// before returning any metadata or fetching bytes for a group recipient.
	if who != file.Owner && who != file.To {
		id, ok := strings.CutPrefix(file.To, "group:")
		if !ok {
			return api.File{}, unavailable()
		}
		allowed, err := groups.Access(ctx, id)
		if err != nil {
			return api.File{}, err
		}
		if !allowed {
			return api.File{}, unavailable()
		}
	}
	return file, nil
}

func get(ctx modkit.Context, in api.ByID) (api.File, error)    { return lookup(ctx, "get", in) }
func remove(ctx modkit.Context, in api.ByID) (api.File, error) { return lookup(ctx, "delete", in) }
func download(ctx modkit.Context, in api.ByID) (api.DownloadResult, error) {
	if _, err := get(ctx, in); err != nil {
		return api.DownloadResult{}, err
	}
	return one[api.DownloadResult](ctx, "download", map[string]string{"caller": ctx.Caller().ID, "id": in.ID})
}
