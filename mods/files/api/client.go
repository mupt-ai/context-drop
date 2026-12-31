// Package api provides typed calls for private file attachments.
package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name           = "files"
	UploadMethod   = Name + ".upload"
	GetMethod      = Name + ".get"
	DownloadMethod = Name + ".download"
	DeleteMethod   = Name + ".delete"
	MaxBytes       = 512 * 1024
	MaxNameBytes   = 255
)

type UploadInput struct {
	Name string `json:"name"`
	To   string `json:"to"`
	Data string `json:"data"` // Canonical padded standard base64.
}

type ByID struct {
	ID string `json:"id"`
}

type File struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Owner     string `json:"owner"`
	To        string `json:"to"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
	CreatedAt string `json:"created_at"`
}

type DownloadResult struct {
	File File   `json:"file"`
	Data string `json:"data"`
}

func Upload(ctx modkit.Invoker, in UploadInput) (File, error) {
	return modkit.Invoke[File](ctx, UploadMethod, in)
}
func Get(ctx modkit.Invoker, id string) (File, error) {
	return modkit.Invoke[File](ctx, GetMethod, ByID{id})
}
func Download(ctx modkit.Invoker, id string) (DownloadResult, error) {
	return modkit.Invoke[DownloadResult](ctx, DownloadMethod, ByID{id})
}
func Delete(ctx modkit.Invoker, id string) (File, error) {
	return modkit.Invoke[File](ctx, DeleteMethod, ByID{id})
}
