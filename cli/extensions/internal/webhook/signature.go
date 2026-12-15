// Package webhook authenticates bounded raw request bodies before decoding.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
)

func Read(w http.ResponseWriter, r *http.Request, secret, header, prefix string) []byte {
	sig := r.Header.Values(header)
	if secret == "" || len(sig) != 1 || len(sig[0]) != len(prefix)+64 {
		w.WriteHeader(http.StatusUnauthorized)
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	if !hmac.Equal([]byte(sig[0]), []byte(prefix+hex.EncodeToString(mac.Sum(nil)))) {
		w.WriteHeader(http.StatusUnauthorized)
		return nil
	}
	return body
}
