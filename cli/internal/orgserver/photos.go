package orgserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/storage"
)

// Photos. A person may put up a photo of themselves: it is theirs in every org they are in, and only
// they change it. A machine shows a computer unless whoever manages it (an owner, or whoever added it)
// picks one: the photo of someone in the org, which follows that person's photo for as long as they
// stay in the org, or one uploaded for the machine alone.
//
// Every photo is decoded and drawn again here, at most photoSide pixels a side, as a PNG or a JPEG:
// what is kept is pixels, never what else the file carried (its metadata, or anything hidden after
// the image). The pictures themselves are objects in the server's storage (a bucket, or a folder), under
// photos/<version>; the tables keep which object each is. Photos are served only to the page on the console's own origin, to someone who shares
// an org with whoever is in them, except a machine's photo at the signed address Slack shows it from.

const photoSchema = `
CREATE TABLE IF NOT EXISTS user_photos (
	user_id TEXT PRIMARY KEY,
	type TEXT NOT NULL,
	ref TEXT NOT NULL,
	version TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS machine_photos (
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	source TEXT NOT NULL,
	user_id TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL DEFAULT '',
	ref TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL,
	PRIMARY KEY (org, machine)
)`

const (
	// photoUploadMax is the most an upload may weigh; the page sends far less, a photo it has already
	// scaled down.
	photoUploadMax = 4 << 20
	// photoSourceMax is the widest and tallest picture taken, and photoSourcePixels the most pixels:
	// a small file can claim to be huge, so its size is checked before it is decoded.
	photoSourceMax    = 4096
	photoSourcePixels = 4096 * 4096
	// photoSide is the most pixels a side of a kept photo has.
	photoSide = 512

	// A machine's photo comes from someone in the org, or was uploaded for it.
	photoFromPerson = "person"
	photoUploaded   = "upload"
)

// machinePresets are the drawings a machine can show instead of a photo, beside the default computer:
// the page draws them, so the server keeps only which one.
var machinePresets = map[string]bool{"laptop": true, "server": true}

// photo is a kept picture: PNG or JPEG bytes, and a version that changes whenever it does.
type photo struct {
	Type    string
	Data    []byte
	Version string
}

// errPhoto is a picture that can't be taken, and why.
type errPhoto struct{ msg string }

func (e *errPhoto) Error() string { return e.msg }

// cleanPhoto decodes an uploaded picture, PNG or JPEG, and draws it again at most photoSide pixels a
// side: a JPEG where every pixel is opaque, else a PNG.
func cleanPhoto(raw []byte) (photo, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "png" && format != "jpeg") {
		return photo{}, &errPhoto{"a photo is a PNG or JPEG image"}
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > photoSourceMax || cfg.Height > photoSourceMax || cfg.Width*cfg.Height > photoSourcePixels {
		return photo{}, &errPhoto{fmt.Sprintf("a photo is at most %d by %d pixels", photoSourceMax, photoSourceMax)}
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return photo{}, &errPhoto{"the photo could not be read: " + err.Error()}
	}
	out := shrink(img, photoSide)
	var buf bytes.Buffer
	p := photo{Version: newID()}
	if out.Opaque() {
		p.Type = "image/jpeg"
		err = jpeg.Encode(&buf, out, &jpeg.Options{Quality: 88})
	} else {
		p.Type = "image/png"
		err = (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&buf, out)
	}
	if err != nil {
		return photo{}, err
	}
	p.Data = buf.Bytes()
	return p, nil
}

// shrink draws img onto a new RGBA picture, scaled down by averaging so that neither side is more than
// side pixels; a smaller picture keeps its size.
func shrink(img image.Image, side int) *image.RGBA {
	b := img.Bounds()
	src := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	sw, sh := b.Dx(), b.Dy()
	if sw <= side && sh <= side {
		return src
	}
	dw, dh := side, side
	if sw > sh {
		dh = max(1, sh*side/sw)
	} else {
		dw = max(1, sw*side/sh)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for dy := 0; dy < dh; dy++ {
		y0, y1 := dy*sh/dh, max((dy+1)*sh/dh, dy*sh/dh+1)
		for dx := 0; dx < dw; dx++ {
			x0, x1 := dx*sw/dw, max((dx+1)*sw/dw, dx*sw/dw+1)
			var r, g, bl, a, n int
			for y := y0; y < y1; y++ {
				row := src.Pix[y*src.Stride:]
				for x := x0; x < x1; x++ {
					px := row[x*4 : x*4+4]
					r, g, bl, a = r+int(px[0]), g+int(px[1]), bl+int(px[2]), a+int(px[3])
					n++
				}
			}
			o := dst.Pix[dy*dst.Stride+dx*4:]
			o[0], o[1], o[2], o[3] = uint8(r/n), uint8(g/n), uint8(bl/n), uint8(a/n)
		}
	}
	return dst
}

// ———— Where the pictures are kept ————

// SetObjects has the store keep photos in o: the server's bucket, or a folder. Set it before serving.
func (s *Store) SetObjects(o storage.Objects) { s.objects = o }

// photoKey is the object a photo is kept in. Each upload has a new version, so a new object: one
// already served is never changed under its address.
func photoKey(p photo) string {
	ext := ".png"
	if p.Type == "image/jpeg" {
		ext = ".jpg"
	}
	return "photos/" + p.Version + ext
}

// putPhoto stores a photo's picture and returns its object's key, before any row names it.
func (s *Store) putPhoto(p photo) (string, error) {
	key := photoKey(p)
	ctx, cancel := context.WithTimeout(context.Background(), objectWait)
	defer cancel()
	if err := s.objects.PutObject(ctx, key, p.Type, p.Data); err != nil {
		return "", fmt.Errorf("store the photo: %w", err)
	}
	return key, nil
}

// loadPhoto reads the picture a row names. One whose object is gone is no photo.
func (s *Store) loadPhoto(typ, ref, version string) (photo, bool, error) {
	if ref == "" {
		return photo{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectWait)
	defer cancel()
	data, err := s.objects.GetObject(ctx, ref)
	if errors.Is(err, storage.ErrNotFound) {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	return photo{Type: typ, Data: data, Version: version}, true, nil
}

// dropPhotos deletes pictures no row names any more. It is best effort: an object left behind costs
// a few kilobytes, and nothing points to it.
func (s *Store) dropPhotos(refs ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), objectWait)
	defer cancel()
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		if err := s.objects.DeleteObject(ctx, ref); err != nil {
			slog.Warn("delete a photo no longer shown", "object", ref, "err", err)
		}
	}
}

// objectWait is how long a photo may take to reach or leave storage.
const objectWait = 20 * time.Second

// photoRefs are the objects a query's rows name, read inside tx before the rows go.
func photoRefs(tx *db.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		if ref != "" {
			out = append(out, ref)
		}
	}
	return out, rows.Err()
}

// ———— The store ————

// SetUserPhoto puts up a person's photo, in place of any they had.
func (s *Store) SetUserPhoto(userID string, p photo) error {
	ref, err := s.putPhoto(p)
	if err != nil {
		return err
	}
	var old []string
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM user_photos WHERE user_id = ?`+tx.ForUpdate(), userID); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO user_photos (user_id, type, ref, version) VALUES (?, ?, ?, ?)
			ON CONFLICT (user_id) DO UPDATE SET type = excluded.type, ref = excluded.ref, version = excluded.version`,
			userID, p.Type, ref, p.Version)
		return err
	})
	if err != nil {
		s.dropPhotos(ref)
		return err
	}
	s.changed.Store(true)
	s.dropPhotos(old...)
	return nil
}

// RemoveUserPhoto takes a person's photo down. The machines that show it show a computer again.
func (s *Store) RemoveUserPhoto(userID string) error {
	var old []string
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM user_photos WHERE user_id = ?`+tx.ForUpdate(), userID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM user_photos WHERE user_id = ?`, userID)
		return err
	})
	if err == nil {
		s.changed.Store(true)
		s.dropPhotos(old...)
	}
	return err
}

// userPhoto is a person's photo, if they have one.
func (s *Store) userPhoto(userID string) (photo, bool, error) {
	var typ, ref, version string
	err := s.db.QueryRow(`SELECT type, ref, version FROM user_photos WHERE user_id = ?`, userID).Scan(&typ, &ref, &version)
	if db.NoRows(err) {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	return s.loadPhoto(typ, ref, version)
}

// userPhotoVersion is the version of a person's photo, or empty when they have none.
func (s *Store) userPhotoVersion(userID string) string {
	var v string
	_ = s.db.QueryRow(`SELECT version FROM user_photos WHERE user_id = ?`, userID).Scan(&v)
	return v
}

// sharesOrg reports whether two people are in one org together.
func (s *Store) sharesOrg(a, b string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM org_members x JOIN org_members y ON y.org = x.org
		WHERE x.user_id = ? AND y.user_id = ?`, a, b).Scan(&n)
	return err == nil && n > 0
}

// inOrgNow reports whether a person is in an org.
func (s *Store) inOrgNow(org, userID string) bool { return s.Role(org, userID) != "" }

// SetMachinePhoto gives a machine a photo uploaded for it.
func (s *Store) SetMachinePhoto(org, machine string, p photo) error {
	ref, err := s.putPhoto(p)
	if err != nil {
		return err
	}
	err = s.setMachinePhoto(org, machine, func(tx *db.Tx) error {
		_, err := tx.Exec(`INSERT INTO machine_photos (org, machine, source, user_id, type, ref, version) VALUES (?, ?, ?, '', ?, ?, ?)
			ON CONFLICT (org, machine) DO UPDATE SET source = excluded.source, user_id = '', type = excluded.type,
				ref = excluded.ref, version = excluded.version`, org, machine, photoUploaded, p.Type, ref, p.Version)
		return err
	})
	if err != nil {
		s.dropPhotos(ref)
	}
	return err
}

// SetMachinePerson has a machine show the photo of someone in its org, whatever photo they put up,
// for as long as they are in it.
func (s *Store) SetMachinePerson(org, machine, userID string) error {
	return s.setMachinePhoto(org, machine, func(tx *db.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM org_members WHERE org = ? AND user_id = ?`, org, userID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("person %w in org %s", ErrNotFound, org)
		}
		_, err := tx.Exec(`INSERT INTO machine_photos (org, machine, source, user_id, type, ref, version) VALUES (?, ?, ?, ?, '', '', ?)
			ON CONFLICT (org, machine) DO UPDATE SET source = excluded.source, user_id = excluded.user_id, type = '', ref = '',
				version = excluded.version`, org, machine, photoFromPerson, userID, newID())
		return err
	})
}

// SetMachinePreset has a machine show one of the page's drawings, a name in machinePresets.
func (s *Store) SetMachinePreset(org, machine, preset string) error {
	if !machinePresets[preset] {
		return fmt.Errorf("%w: a machine's drawing is laptop or server", errBadRequest)
	}
	return s.setMachinePhoto(org, machine, func(tx *db.Tx) error {
		_, err := tx.Exec(`INSERT INTO machine_photos (org, machine, source, user_id, type, ref, version) VALUES (?, ?, ?, '', '', '', ?)
			ON CONFLICT (org, machine) DO UPDATE SET source = excluded.source, user_id = '', type = '', ref = '',
				version = excluded.version`, org, machine, preset, newID())
		return err
	})
}

// RemoveMachinePhoto has a machine show a computer again.
func (s *Store) RemoveMachinePhoto(org, machine string) error {
	return s.setMachinePhoto(org, machine, func(tx *db.Tx) error {
		_, err := tx.Exec(`DELETE FROM machine_photos WHERE org = ? AND machine = ?`, org, machine)
		return err
	})
}

// setMachinePhoto changes a machine's photo while holding its row, so a machine leaving at the same
// moment takes its photo with it. The picture uploaded for it before, if any, is deleted after.
func (s *Store) setMachinePhoto(org, machine string, fn func(tx *db.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var old []string
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var name string
		if err := tx.QueryRow(`SELECT name FROM machines WHERE org = ? AND name = ?`+tx.ForUpdate(), org, machine).Scan(&name); db.NoRows(err) {
			return fmt.Errorf("machine %s %w in org %s", machine, ErrNotFound, org)
		} else if err != nil {
			return err
		}
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM machine_photos WHERE org = ? AND machine = ?`, org, machine); err != nil {
			return err
		}
		return fn(tx)
	})
	if err == nil {
		s.changed.Store(true)
		s.dropPhotos(old...)
	}
	return err
}

// machinePhotoRef is what a machine shows: a photo uploaded for it, or the person whose photo it
// follows. Someone who left the org, or never was in it, is not followed.
type machinePhotoRef struct {
	source  string
	userID  string
	version string // the uploaded photo's, or the person's photo's; empty when they have none
}

// machinePhotos are the photos an org's machines show, by machine.
func (s *Store) machinePhotos(org string) (map[string]machinePhotoRef, error) {
	rows, err := s.db.Query(`SELECT p.machine, p.source, p.user_id, p.version, COALESCE(u.version, '')
		FROM machine_photos p
		LEFT JOIN org_members m ON m.org = p.org AND m.user_id = p.user_id
		LEFT JOIN user_photos u ON u.user_id = m.user_id
		WHERE p.org = ? AND (p.source <> ? OR m.user_id IS NOT NULL)`, org, photoFromPerson)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]machinePhotoRef{}
	for rows.Next() {
		var name, own, theirs string
		var ref machinePhotoRef
		if err := rows.Scan(&name, &ref.source, &ref.userID, &own, &theirs); err != nil {
			return nil, err
		}
		ref.version = own
		if ref.source == photoFromPerson {
			ref.version = theirs
		}
		out[name] = ref
	}
	return out, rows.Err()
}

// machinePhoto is the picture a machine shows, if it shows one.
func (s *Store) machinePhoto(org, machine string) (photo, bool, error) {
	var source, userID, typ, ref, version string
	err := s.db.QueryRow(`SELECT source, user_id, type, ref, version FROM machine_photos WHERE org = ? AND machine = ?`, org, machine).
		Scan(&source, &userID, &typ, &ref, &version)
	if db.NoRows(err) {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	switch {
	case source == photoFromPerson:
		if !s.inOrgNow(org, userID) {
			return photo{}, false, nil
		}
		return s.userPhoto(userID)
	case source != photoUploaded: // a drawing the page makes, or a kind this version doesn't know
		return photo{}, false, nil
	}
	return s.loadPhoto(typ, ref, version)
}

// forgetPhotoOf stops an org's machines following the photo of someone no longer in it.
func forgetPhotoOf(tx *db.Tx, org, userID string) error {
	_, err := tx.Exec(`DELETE FROM machine_photos WHERE org = ? AND source = ? AND user_id = ?`, org, photoFromPerson, userID)
	return err
}

// ———— The console ————

// Where the page finds a photo. The version makes a changed photo a new address.
func personPhotoURL(userID, version string) string {
	if version == "" {
		return ""
	}
	return "/api/photos/people/" + url.PathEscape(userID) + "?v=" + url.QueryEscape(version)
}

func machinePhotoURL(org, machine, version string) string {
	return "/api/photos/machines/" + url.PathEscape(machine) + "?org=" + url.QueryEscape(org) + "&v=" + url.QueryEscape(version)
}

func (s *Server) registerPhotos(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/me/photo", s.webAPI(person, s.handleWebSetMyPhoto))
	mux.HandleFunc("DELETE /api/me/photo", s.webAPI(person, s.handleWebRemoveMyPhoto))
	mux.HandleFunc("PUT /api/machines/{name}/photo", s.webAPI(signedIn, s.handleWebUploadMachinePhoto))
	mux.HandleFunc("POST /api/machines/{name}/photo", s.webAPI(signedIn, s.handleWebPickMachinePhoto))
	mux.HandleFunc("DELETE /api/machines/{name}/photo", s.webAPI(signedIn, s.handleWebRemoveMachinePhoto))
	mux.HandleFunc("GET /api/photos/people/{id}", s.webImage(s.handleWebPersonPhoto))
	mux.HandleFunc("GET /api/photos/machines/{name}", s.webImage(s.handleWebMachinePhoto))
	mux.HandleFunc("GET /api/photos/agents/{name}", s.webImage(s.handleWebAgentPhoto))
	mux.HandleFunc(publicMachinePhotoRoute, s.handlePublicMachinePhoto)
	s.registerOrgPhotos(mux)
	s.registerOrgNames(mux)
	s.registerStyle(mux)
}

// machinePhotosFor fills in, on the console's list of an org's machines, the picture each shows and
// whether the session may change it.
func (s *Server) machinePhotosFor(org string, c webCaller, role string, machines []pool.MachineInfo) error {
	refs, err := s.store.machinePhotos(org)
	if err != nil {
		return err
	}
	for i := range machines {
		m := &machines[i]
		m.PhotoEditable = managesMachine(c, role, *m)
		ref, ok := refs[m.Name]
		if !ok {
			continue
		}
		m.PhotoSource = ref.source
		switch {
		case ref.source == photoFromPerson:
			m.PhotoPerson = ref.userID
			m.Photo = personPhotoURL(ref.userID, ref.version)
		case ref.source == photoUploaded && ref.version != "":
			m.Photo = machinePhotoURL(org, m.Name, ref.version)
		}
	}
	return nil
}

// readPhoto reads and cleans the picture a request carries, or answers why it can't.
func readPhoto(w http.ResponseWriter, r *http.Request) (photo, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, photoUploadMax))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("a photo is at most %d MB", photoUploadMax>>20))
		return photo{}, false
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad_request", "the photo did not arrive whole")
		return photo{}, false
	}
	p, err := cleanPhoto(raw)
	var bad *errPhoto
	if errors.As(err, &bad) {
		writeError(w, http.StatusBadRequest, "bad_photo", bad.msg)
		return photo{}, false
	}
	if err != nil {
		storeError(w, err)
		return photo{}, false
	}
	return p, true
}

// handleWebSetMyPhoto puts up a photo of the person signed in.
func (s *Server) handleWebSetMyPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	p, ok := readPhoto(w, r)
	if !ok {
		return
	}
	if err := s.store.SetUserPhoto(c.user.ID, p); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"photo": personPhotoURL(c.user.ID, p.Version)})
}

// handleWebRemoveMyPhoto takes the photo of the person signed in down.
func (s *Server) handleWebRemoveMyPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	if err := s.store.RemoveUserPhoto(c.user.ID); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// photoManager admits a change to a machine's photo by whoever manages the machine: an owner, or the
// person who added it; or, in a machine's session, that machine alone. It returns the org.
func (s *Server) photoManager(w http.ResponseWriter, r *http.Request, c webCaller, name string) (string, bool) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return "", false
	}
	list, err := s.store.Machines(org)
	if err != nil {
		storeError(w, err)
		return "", false
	}
	for _, m := range list {
		if m.Name != name {
			continue
		}
		if !managesMachine(c, role, m) {
			writeError(w, http.StatusForbidden, "forbidden", "only an owner of "+org+", or whoever added "+name+", changes its photo")
			return "", false
		}
		return org, true
	}
	writeError(w, http.StatusNotFound, "not_found", "no machine named "+name+" in org "+org)
	return "", false
}

// managesMachine reports whether a session may change a machine's photo.
func managesMachine(c webCaller, role string, m pool.MachineInfo) bool {
	if c.user == nil {
		return c.machine == m.Name
	}
	return role == roleOwner || (m.AddedByID != "" && m.AddedByID == c.user.ID)
}

func (s *Server) handleWebUploadMachinePhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	name := r.PathValue("name")
	org, ok := s.photoManager(w, r, c, name)
	if !ok {
		return
	}
	p, ok := readPhoto(w, r)
	if !ok {
		return
	}
	if err := s.store.SetMachinePhoto(org, name, p); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"photo": machinePhotoURL(org, name, p.Version)})
}

// handleWebPickMachinePhoto has a machine follow the photo of someone in its org ({"person": ID}), or
// show one of the page's drawings ({"preset": "laptop"} or "server"). It takes exactly one of them,
// and nothing else.
func (s *Server) handleWebPickMachinePhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	name := r.PathValue("name")
	org, ok := s.photoManager(w, r, c, name)
	if !ok {
		return
	}
	var in struct {
		Person *string `json:"person"`
		Preset *string `json:"preset"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "send {\"person\": ID} or {\"preset\": \"laptop\" or \"server\"}: "+err.Error())
		return
	}
	switch {
	case (in.Person == nil) == (in.Preset == nil):
		writeError(w, http.StatusBadRequest, "bad_request", "send either a person or a preset, not both or neither")
	case in.Preset != nil:
		if err := s.store.SetMachinePreset(org, name, *in.Preset); err != nil {
			storeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"photo_source": *in.Preset})
	case strings.TrimSpace(*in.Person) == "":
		writeError(w, http.StatusBadRequest, "bad_request", "name the person whose photo it shows")
	default:
		if err := s.store.SetMachinePerson(org, name, *in.Person); err != nil {
			storeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"photo": personPhotoURL(*in.Person, s.store.userPhotoVersion(*in.Person))})
	}
}

func (s *Server) handleWebRemoveMachinePhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	name := r.PathValue("name")
	org, ok := s.photoManager(w, r, c, name)
	if !ok {
		return
	}
	if err := s.store.RemoveMachinePhoto(org, name); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWebPersonPhoto serves a person's photo to them, and to anyone in an org with them; to anyone
// else it is not there.
func (s *Server) handleWebPersonPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	id := r.PathValue("id")
	var may bool
	switch {
	case c.user != nil:
		may = c.user.ID == id || s.store.sharesOrg(c.user.ID, id)
	default:
		may = s.store.inOrgNow(c.org, id)
	}
	if !may {
		writeError(w, http.StatusNotFound, "not_found", "no such photo")
		return
	}
	p, found, err := s.store.userPhoto(id)
	servePhoto(w, r, p, found, err)
}

// handleWebMachinePhoto serves the picture a machine shows, to anyone in its org.
func (s *Server) handleWebMachinePhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	p, found, err := s.store.machinePhoto(org, r.PathValue("name"))
	servePhoto(w, r, p, found, err)
}

func servePhoto(w http.ResponseWriter, r *http.Request, p photo, found bool, err error) {
	switch {
	case err != nil:
		storeError(w, err)
		return
	case !found:
		writeError(w, http.StatusNotFound, "not_found", "no such photo")
		return
	}
	h := w.Header()
	etag := `"` + p.Version + `"`
	h.Set("ETag", etag)
	// Asked again each time it is shown, so whoever is no longer in an org with its person stops
	// seeing it; unchanged, the answer is a few bytes.
	h.Set("Cache-Control", "private, no-cache")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", p.Type)
	_, _ = w.Write(p.Data)
}

// webImage admits a request for a picture the page shows. An <img> can't carry webHeader, so instead
// the browser must say the request came from the console's own page; the picture may then be shown
// only on that page's origin. The session is the same as for the rest of the page's calls.
func (s *Server) webImage(h func(http.ResponseWriter, *http.Request, webCaller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.onConsole(r) {
			http.NotFound(w, r)
			return
		}
		webHeaders(w)
		hd := w.Header()
		hd.Set("Cross-Origin-Resource-Policy", "same-origin")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		if site := r.Header.Get("Sec-Fetch-Site"); site != "same-origin" && r.Header.Get(webHeader) != "web" {
			writeError(w, http.StatusForbidden, "forbidden", "photos are shown only on the console's own page")
			return
		}
		c, ok, done := s.webSessionOf(w, r)
		if done {
			return
		}
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "sign in first")
			return
		}
		h(w, r, c)
	}
}

// ———— A machine's photo outside the console ————

// Slack shows the photo of an agent's machine beside what the agent posts, as the console does. Slack
// fetches it from an address the server signs, which names the org, the machine, and the photo's
// version: it stops working once the machine shows another photo or none, or the person whose photo it
// follows leaves the org. Without the server's token key, which Slack needs anyway, there is none.

// publicMachinePhotoRoute is where Slack fetches a machine's photo, on the server's public side too
// (PublicHandler).
const publicMachinePhotoRoute = "GET /v1/photos/machines/{token}"

// publicMachinePhoto is the address Slack fetches a machine's photo from, or "" when it shows none or
// Slack could not reach this server.
func (s *Server) publicMachinePhoto(org, machine string) string {
	base := strings.TrimRight(s.PublicURL, "/")
	if !strings.HasPrefix(base, "https://") {
		return ""
	}
	refs, err := s.store.machinePhotos(org)
	if err != nil {
		s.log.Warn("machine photos", "err", err)
		return ""
	}
	ref := refs[machine]
	if (ref.source != photoUploaded && ref.source != photoFromPerson) || ref.version == "" {
		return ""
	}
	token, ok := s.store.photoToken(org, machine, ref.version)
	if !ok {
		return ""
	}
	return base + "/v1/photos/machines/" + token
}

// photoToken names a version of a machine's photo, signed with the server's token key.
func (s *Store) photoToken(org, machine, version string) (string, bool) {
	body := base64.RawURLEncoding.EncodeToString([]byte(org + "\x00" + machine + "\x00" + version))
	sig, ok := s.photoSig(body)
	return body + "." + sig, ok
}

func (s *Store) photoSig(body string) (string, bool) {
	s.mu.Lock()
	key := s.sealKey
	s.mu.Unlock()
	if key == nil {
		return "", false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("machine photo\x00" + body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), true
}

// handlePublicMachinePhoto serves a machine's photo at an address publicMachinePhoto made, while it
// still shows that photo.
func (s *Server) handlePublicMachinePhoto(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	body, sig, _ := strings.Cut(r.PathValue("token"), ".")
	want, ok := s.store.photoSig(body)
	raw, err := base64.RawURLEncoding.DecodeString(body)
	parts := strings.Split(string(raw), "\x00")
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(want)) || len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	org, machine, version := parts[0], parts[1], parts[2]
	p, found, err := s.store.machinePhoto(org, machine)
	switch {
	case err != nil:
		storeError(w, err)
		return
	case !found || p.Version != version:
		http.NotFound(w, r)
		return
	}
	// The address changes with the photo, so what is served at it never does.
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("Content-Type", p.Type)
	_, _ = w.Write(p.Data)
}

// ———— An org's photo ————

// An org can have a photo, shown in the org switcher; its owners put it up and take it down, and
// everyone in it sees it. Without one the org shows its initial.

const orgPhotoSchema = `
CREATE TABLE IF NOT EXISTS org_photos (
	org TEXT PRIMARY KEY,
	type TEXT NOT NULL,
	ref TEXT NOT NULL,
	version TEXT NOT NULL
)`

// SetOrgPhoto puts up an org's photo, in place of any it had.
func (s *Store) SetOrgPhoto(org string, p photo) error {
	ref, err := s.putPhoto(p)
	if err != nil {
		return err
	}
	var old []string
	err = s.inOrg(org, func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM org_photos WHERE org = ?`, org); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO org_photos (org, type, ref, version) VALUES (?, ?, ?, ?)
			ON CONFLICT (org) DO UPDATE SET type = excluded.type, ref = excluded.ref, version = excluded.version`,
			org, p.Type, ref, p.Version)
		return err
	})
	if err != nil {
		s.dropPhotos(ref)
		return err
	}
	s.dropPhotos(old...)
	return nil
}

// RemoveOrgPhoto takes an org's photo down.
func (s *Store) RemoveOrgPhoto(org string) error {
	var old []string
	err := s.inOrg(org, func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM org_photos WHERE org = ?`, org); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM org_photos WHERE org = ?`, org)
		return err
	})
	if err == nil {
		s.dropPhotos(old...)
	}
	return err
}

func (s *Store) orgPhoto(org string) (photo, bool, error) {
	var typ, ref, version string
	err := s.db.QueryRow(`SELECT type, ref, version FROM org_photos WHERE org = ?`, org).Scan(&typ, &ref, &version)
	if db.NoRows(err) {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	return s.loadPhoto(typ, ref, version)
}

// orgPhotoVersions are the versions of the photos of the orgs that have one.
func (s *Store) orgPhotoVersions(orgs []string) map[string]string {
	out := map[string]string{}
	for _, org := range orgs {
		var v string
		if s.db.QueryRow(`SELECT version FROM org_photos WHERE org = ?`, org).Scan(&v) == nil {
			out[org] = v
		}
	}
	return out
}

func orgPhotoURL(org, version string) string {
	if version == "" {
		return ""
	}
	return "/api/photos/orgs/" + url.PathEscape(org) + "?v=" + url.QueryEscape(version)
}

func (s *Server) registerOrgPhotos(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/org/photo", s.webAPI(person, s.handleWebSetOrgPhoto))
	mux.HandleFunc("DELETE /api/org/photo", s.webAPI(person, s.handleWebRemoveOrgPhoto))
	mux.HandleFunc("GET /api/photos/orgs/{org}", s.webImage(s.handleWebOrgPhoto))
}

func (s *Server) handleWebSetOrgPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "changes its photo")
	if !ok {
		return
	}
	p, ok := readPhoto(w, r)
	if !ok {
		return
	}
	if err := s.store.SetOrgPhoto(org, p); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"photo": orgPhotoURL(org, p.Version)})
}

func (s *Server) handleWebRemoveOrgPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "changes its photo")
	if !ok {
		return
	}
	if err := s.store.RemoveOrgPhoto(org); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWebOrgPhoto serves an org's photo to anyone in it; to anyone else it is not there.
func (s *Server) handleWebOrgPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	org := r.PathValue("org")
	if (c.user != nil && s.store.Role(org, c.user.ID) == "") || (c.user == nil && c.org != org) {
		writeError(w, http.StatusNotFound, "not_found", "no such photo")
		return
	}
	p, found, err := s.store.orgPhoto(org)
	servePhoto(w, r, p, found, err)
}

// withOrgPhotos says where the page finds each org's photo.
func (s *Server) withOrgPhotos(orgs []OrgRole) {
	ids := make([]string, len(orgs))
	for i, o := range orgs {
		ids[i] = o.ID
	}
	v := s.store.orgPhotoVersions(ids)
	for i := range orgs {
		orgs[i].Photo = orgPhotoURL(orgs[i].ID, v[orgs[i].ID])
	}
	s.withOrgNames(orgs)
}
