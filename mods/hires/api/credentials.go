package api

import (
	"crypto/sha256"
	"encoding/base64"

	"contextdrop.dev/context-drop/modkit"
)

const RotateWorkerKeyMethod = Name + ".rotateWorkerKey"

type RotateWorkerKeyInput struct {
	ID            string `json:"id"`
	CurrentDigest string `json:"current_digest"`
}

// RotateWorkerKey requires the owner's session and proof of the generation
// being replaced. Never put the old bearer in method arguments.
func RotateWorkerKey(owner modkit.Invoker, id, current string) (string, error) {
	digest := sha256.Sum256([]byte(current))
	return modkit.Invoke[string](owner, RotateWorkerKeyMethod, RotateWorkerKeyInput{ID: id, CurrentDigest: base64.RawURLEncoding.EncodeToString(digest[:])})
}
