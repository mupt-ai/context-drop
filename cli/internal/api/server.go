package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/drop"
	"contextdrop.dev/context-drop/internal/storage"
)

type Server struct {
	baseURL     string
	store       storage.Store
	uploadToken string
	defaultTTL  time.Duration
	maxTTL      time.Duration
	maxBytes    int64
	limiter     *uploadLimiter
	proxyHops   int
	log         *slog.Logger
	orgs        OrgRoutes
}

// OrgRoutes adds the org endpoints (join, list, read, send, and the daemon
// connection) to the server's routes.
type OrgRoutes interface {
	Register(mux *http.ServeMux)
	DropUpload(http.HandlerFunc) http.HandlerFunc
	DropPolicy(string) (string, string, error)
	AllowDownload(http.ResponseWriter, *http.Request, drop.Metadata) bool
}

type Options struct {
	BaseURL     string
	Store       storage.Store
	UploadToken string
	DefaultTTL  time.Duration
	MaxTTL      time.Duration
	MaxBytes    int64
	// UploadsPerHour and UploadBytesPerHour cap anonymous uploads per client
	// IP. Zero disables a cap. Uploads with the upload token are not limited.
	UploadsPerHour     int
	UploadBytesPerHour int64
	// ProxyHops is how many trusted proxies append to X-Forwarded-For in front
	// of the server; clients are identified by the entry the outermost appended.
	// Zero uses the connection's address.
	ProxyHops int
	Logger    *slog.Logger
	// Orgs, when set, serves the org endpoints beside the upload endpoints.
	Orgs OrgRoutes
}

func NewServer(opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		baseURL:     strings.TrimRight(opts.BaseURL, "/"),
		store:       opts.Store,
		uploadToken: opts.UploadToken,
		defaultTTL:  opts.DefaultTTL,
		maxTTL:      opts.MaxTTL,
		maxBytes:    opts.MaxBytes,
		limiter:     newUploadLimiter(opts.UploadsPerHour, opts.UploadBytesPerHour, time.Hour),
		proxyHops:   opts.ProxyHops,
		log:         logger,
		orgs:        opts.Orgs,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /v1/drops", s.handleCreateDrop)
	if s.orgs != nil {
		mux.HandleFunc("POST /v1/{org}/drops", s.orgs.DropUpload(s.handleCreateDrop))
	}
	mux.HandleFunc("GET /d/{id}", s.handleGetDrop)
	if s.orgs != nil {
		s.orgs.Register(mux)
	}
	return SecureHeaders(mux)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleCreateDrop(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("org")
	if org == "" && (s.baseURL == "https://cdrop.dev" || s.baseURL == "https://contextdrop.dev") {
		writeError(w, 401, "Uploads require org membership. Run cdrop update and cdrop setup to join an org, then retry.")
		return
	}
	if org != "" && s.uploadToken != "" && subtle.ConstantTimeCompare([]byte(s.uploadToken), []byte(r.Header.Get("X-Upload-Token"))) != 1 {
		writeError(w, http.StatusUnauthorized, "server upload token required")
		return
	}
	if org == "" && !s.authorizeUpload(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="context-drop-upload"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	limiter, client := s.limiter, ""
	if s.uploadToken != "" {
		limiter = nil // authenticated uploaders are trusted
	}
	if limiter != nil {
		client = ClientIP(r, s.proxyHops)
	}
	if ok, retry := limiter.allow(client); !ok {
		tooMany(w, retry)
		return
	}

	filename := drop.SafeFilename(r.Header.Get("X-Filename"))
	if filename == "drop" {
		filename = "upload"
	}

	ttl, err := s.parseTTL(r.Header.Get("X-TTL"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	body := http.MaxBytesReader(w, r.Body, s.maxBytes+1)
	defer body.Close()
	data, err := io.ReadAll(body)
	// Charge whatever was read, before any rejection, so failed and oversized
	// bodies count against the byte budget too.
	if ok, retry := limiter.record(client, int64(len(data))); !ok {
		tooMany(w, retry)
		return
	}
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds max size of %d bytes", s.maxBytes))
		return
	}
	if int64(len(data)) > s.maxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds max size of %d bytes", s.maxBytes))
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "upload is empty")
		return
	}

	choice := r.Header.Get("X-Visibility")
	if len(r.Header.Values("X-Visibility")) > 1 || (choice != "" && choice != "private" && choice != "public") {
		writeError(w, 400, "visibility must be private or public")
		return
	}
	policy, created := "public", ""
	if org != "" {
		policy, created, err = s.orgs.DropPolicy(org)
		if err != nil {
			writeError(w, 503, "cannot verify upload policy")
			return
		}
	}
	if policy == "decide" {
		if choice == "" {
			choice = "private"
		}
	} else if choice != "" && choice != policy {
		writeError(w, 403, "requested visibility conflicts with upload policy: "+policy)
		return
	} else {
		choice = policy
	}
	id, err := drop.NewID()
	if err != nil {
		s.log.Error("generate drop id", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to create drop")
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = contentTypeFromName(filename)
	}
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	if parsed, _, err := mime.ParseMediaType(contentType); err == nil {
		contentType = parsed
	}

	now := time.Now().UTC()
	digest := sha256.Sum256(data)
	privateOrg := ""
	if choice == "private" {
		id = "p." + id
		privateOrg = org
	} else {
		created = ""
	}
	meta := drop.Metadata{
		PrivateOrg:  privateOrg,
		OrgCreated:  created,
		ID:          id,
		ObjectKey:   "drops/" + id + "/" + drop.BlobName,
		Filename:    filename,
		ContentType: contentType,
		Size:        int64(len(data)),
		SHA256:      hex.EncodeToString(digest[:]),
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}

	if err := s.store.Put(r.Context(), meta, bytes.NewReader(data)); err != nil {
		s.log.Error("store drop", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to store drop")
		return
	}

	resp := createDropResponse{
		Visibility:  choice,
		ID:          id,
		URL:         s.dropURL(id),
		ExpiresAt:   meta.ExpiresAt,
		ContentType: meta.ContentType,
		Size:        meta.Size,
	}
	s.log.Info("created drop", "id", id, "size", meta.Size, "expires_at", meta.ExpiresAt)
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) authorizeUpload(r *http.Request) bool {
	if s.uploadToken == "" {
		return true
	}
	const prefix = "Bearer "
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, prefix) {
		return false
	}
	provided := strings.TrimSpace(strings.TrimPrefix(authorization, prefix))
	return subtle.ConstantTimeCompare([]byte(provided), []byte(s.uploadToken)) == 1
}

func (s *Server) handleGetDrop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	id := r.PathValue("id")
	if !drop.ValidID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	meta, err := s.store.GetMeta(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.log.Error("get metadata", "err", err, "id", id)
		writeError(w, http.StatusInternalServerError, "failed to load drop")
		return
	}
	if time.Now().UTC().After(meta.ExpiresAt) {
		writeError(w, http.StatusGone, "drop expired")
		return
	}
	if strings.HasPrefix(id, "p.") || meta.PrivateOrg != "" {
		if s.orgs == nil || meta.PrivateOrg == "" || meta.OrgCreated == "" || meta.ID != id {
			http.NotFound(w, r)
			return
		}
		if !s.orgs.AllowDownload(w, r, meta) {
			return
		}
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	}
	s.serveBlob(w, r, meta)
}

func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request, meta drop.Metadata) {
	blob, err := s.store.GetBlob(r.Context(), meta)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.log.Error("get blob", "err", err, "id", meta.ID)
		writeError(w, http.StatusInternalServerError, "failed to load drop")
		return
	}
	defer blob.Close()

	w.Header().Set("Content-Type", meta.ContentType)
	if meta.PrivateOrg == "" {
		w.Header().Set("Cache-Control", "private, max-age=60")
	}
	w.Header().Set("Content-Disposition", contentDisposition(meta.ContentType, meta.Filename))
	if meta.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	}
	if meta.PrivateOrg != "" {
		if !isSafeInline(meta.ContentType) {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		servePrivate(w, r, blob, meta.Size)
		return
	}
	_, _ = io.Copy(w, blob)
}

func (s *Server) parseTTL(raw string) (time.Duration, error) {
	if raw == "" {
		return s.defaultTTL, nil
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid X-TTL")
	}
	if ttl <= 0 {
		return 0, fmt.Errorf("ttl must be positive")
	}
	if ttl > s.maxTTL {
		return 0, fmt.Errorf("ttl exceeds max of %s", s.maxTTL)
	}
	return ttl, nil
}

func (s *Server) dropURL(id string) string {
	return s.baseURL + "/d/" + id
}

func contentTypeFromName(filename string) string {
	return mime.TypeByExtension(strings.ToLower(filepath.Ext(filename)))
}

func contentDisposition(contentType, filename string) string {
	disposition := "attachment"
	if isSafeInline(contentType) {
		disposition = "inline"
	}
	return mime.FormatMediaType(disposition, map[string]string{"filename": drop.SafeFilename(filename)})
}

func isSafeInline(contentType string) bool {
	switch strings.ToLower(contentType) {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf", "text/plain":
		return true
	default:
		return false
	}
}

// SecureHeaders adds the headers every response from the server carries.
func SecureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

type createDropResponse struct {
	Visibility  string    `json:"visibility"`
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	ExpiresAt   time.Time `json:"expires_at"`
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func tooMany(w http.ResponseWriter, retry time.Duration) {
	secs := int(retry.Seconds()) + 1
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeError(w, http.StatusTooManyRequests, fmt.Sprintf("upload limit reached; retry in %ds", secs))
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
