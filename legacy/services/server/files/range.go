package files

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Stream a single byte range from the bounded file without exposing the store.
func servePrivate(w http.ResponseWriter, r *http.Request, body io.Reader, size int64) {
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Method == http.MethodHead {
		return
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
	if !ok || r.Header.Get("If-Range") != "" {
		_, _ = io.Copy(w, body)
		return
	}
	start, end, valid := byteRange(raw, size)
	if !valid {
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(416)
		return
	}
	if _, err := io.CopyN(io.Discard, body, start); err != nil {
		w.Header().Del("Content-Length")
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.WriteHeader(206)
	_, _ = io.CopyN(w, body, end-start+1)
}

func byteRange(raw string, size int64) (int64, int64, bool) {
	a, b, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, false
	}
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		return max(0, size-n), size - 1, err == nil && n > 0
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if b != "" {
		end, err = strconv.ParseInt(b, 10, 64)
	}
	return start, min(end, size-1), err == nil && end >= start
}
