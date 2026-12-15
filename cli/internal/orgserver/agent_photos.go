package orgserver

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	"image/png"
	"net/http"
	"net/url"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's picture. Whoever may change the agent puts it up (the persistent extension says
// who, through the host); everyone in the org sees it beside the agent in the console, and the agent's
// own apps, such as its Slack bot, are given it when an owner of the org asks. It is kept as the other
// photos are: drawn again here at most photoSide pixels a side, in the server's storage.
//
// A picture belongs to one agent, not to a name: each row names the agent's instance, a mark the
// persistent extension gives it when it is made and never changes. Removing the agent drops its picture,
// and one made again under the name is another instance, so a change that was on its way to the first
// one (an upload, a removal, a sync) neither reads nor changes the second's.

const agentPhotoSchema = `
CREATE TABLE IF NOT EXISTS agent_photos (
	org TEXT NOT NULL,
	agent TEXT NOT NULL,
	instance TEXT NOT NULL,
	type TEXT NOT NULL,
	ref TEXT NOT NULL,
	version TEXT NOT NULL,
	PRIMARY KEY (org, agent, instance)
)`

// SetAgentPhoto puts up a persistent agent's picture, in place of any it had.
func (s *Store) SetAgentPhoto(org, agent, instance string, p photo) error {
	ref, err := s.putPhoto(p)
	if err != nil {
		return err
	}
	var old []string
	err = s.inOrg(org, func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM agent_photos WHERE org = ? AND agent = ? AND instance = ?`, org, agent, instance); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO agent_photos (org, agent, instance, type, ref, version) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (org, agent, instance) DO UPDATE SET type = excluded.type, ref = excluded.ref, version = excluded.version`,
			org, agent, instance, p.Type, ref, p.Version)
		return err
	})
	if err != nil {
		s.dropPhotos(ref)
		return err
	}
	s.dropPhotos(old...)
	return nil
}

// RemoveAgentPhoto takes a persistent agent's picture down; one with none is left as it is. It holds the
// org as SetAgentPhoto does, so the two take turns: what it drops is the picture it deletes the row of. An
// org that is gone has no pictures left to take down.
func (s *Store) RemoveAgentPhoto(org, agent, instance string) error {
	var old []string
	err := s.inOrg(org, func(tx *db.Tx) error {
		var err error
		if old, err = photoRefs(tx, `SELECT ref FROM agent_photos WHERE org = ? AND agent = ? AND instance = ?`, org, agent, instance); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM agent_photos WHERE org = ? AND agent = ? AND instance = ?`, org, agent, instance)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err == nil {
		s.dropPhotos(old...)
	}
	return err
}

// agentPhoto is a persistent agent's picture, if it has one.
func (s *Store) agentPhoto(org, agent, instance string) (photo, bool, error) {
	var typ, ref, version string
	err := s.db.QueryRow(`SELECT type, ref, version FROM agent_photos WHERE org = ? AND agent = ? AND instance = ?`, org, agent, instance).
		Scan(&typ, &ref, &version)
	if db.NoRows(err) {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	return s.loadPhoto(typ, ref, version)
}

// agentPhotoVersion is the version of a persistent agent's picture, or empty when it has none.
func (s *Store) agentPhotoVersion(org, agent, instance string) string {
	v, _ := s.photoVersionForAgent(org, agent, instance)
	return v
}
func (s *Store) photoVersionForAgent(org, agent, instance string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT version FROM agent_photos WHERE org = ? AND agent = ? AND instance = ?`, org, agent, instance).Scan(&v)
	if db.NoRows(err) {
		return "", nil
	}
	return v, err
}

// agentPhotoURL is where the console finds a persistent agent's picture. The version makes a changed
// picture a new address.
func agentPhotoURL(org, agent, version string) string {
	if version == "" {
		return ""
	}
	return "/api/photos/agents/" + url.PathEscape(agent) + "?org=" + url.QueryEscape(org) + "&v=" + url.QueryEscape(version)
}

// handleWebAgentPhoto serves the picture of a persistent agent's at its address to anyone in its org, for
// as long as it is the one kept: the version names the instance's.
func (s *Server) handleWebAgentPhoto(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var typ, ref, version string
	err := s.store.db.QueryRow(`SELECT type, ref, version FROM agent_photos WHERE org = ? AND agent = ? AND version = ?`,
		org, r.PathValue("name"), r.URL.Query().Get("v")).Scan(&typ, &ref, &version)
	if db.NoRows(err) {
		servePhoto(w, r, photo{}, false, nil)
		return
	}
	p, found := photo{}, false
	if err == nil {
		p, found, err = s.store.loadPhoto(typ, ref, version)
	}
	servePhoto(w, r, p, found, err)
}

// ———— What the host gives the persistent extension ————

func (h host) AgentPhoto(org, name, instance string) string {
	return agentPhotoURL(org, name, h.s.store.agentPhotoVersion(org, name, instance))
}

func (h host) SetAgentPhoto(org, name, instance string, raw []byte) (string, error) {
	p, err := cleanPhoto(raw)
	var bad *errPhoto
	if errors.As(err, &bad) {
		return "", pool.Errorf("bad_request", "%s", bad.msg)
	}
	if err != nil {
		return "", err
	}
	if err := h.s.store.SetAgentPhoto(org, name, instance, p); err != nil {
		return "", err
	}
	return agentPhotoURL(org, name, p.Version), nil
}

func (h host) RemoveAgentPhoto(org, name, instance string) error {
	return h.s.store.RemoveAgentPhoto(org, name, instance)
}

// AgentPhotoTo gives one of a persistent agent's own apps at the source named kind its picture, through
// the source (extensionapi.AgentIconer), which checks that the app is the agent's own when it asks the
// provider: no other agent's bot, nor the org's own app, is changed this way.
func (h host) AgentPhotoTo(ctx context.Context, kind, org, name, instance, agent, app string) error {
	src, err := h.source(kind)
	if err != nil {
		return pool.Errorf("not_found", "%s", err.Error())
	}
	iconer, ok := src.(extensionapi.AgentIconer)
	if !ok {
		return pool.Errorf("not_found", "this server cannot change an app's icon on %s", kind)
	}
	p, found, err := h.s.store.agentPhoto(org, name, instance)
	if err != nil {
		return err
	}
	if !found {
		return pool.Errorf("not_found", "%s has no picture to give its app", name)
	}
	icon, err := iconOf(p)
	if err != nil {
		return err
	}
	return iconer.SetAgentIcon(ctx, org, agent, app, icon)
}

// iconSide is the side of the square an agent's picture is drawn on for an app's icon when it is not
// one already: Slack takes 512 to 2000 pixels a side.
const iconSide = 512

// iconOf is a kept picture as an app's icon: as it is when it is a square of at least iconSide pixels,
// and otherwise drawn again, scaled to fit, in the middle of a clear iconSide square, as a PNG.
func iconOf(p photo) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(p.Data))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if b.Dx() == b.Dy() && b.Dx() >= iconSide {
		return p.Data, nil
	}
	scale := float64(iconSide) / float64(max(b.Dx(), b.Dy()))
	w, h := max(1, int(float64(b.Dx())*scale)), max(1, int(float64(b.Dy())*scale))
	off := image.Pt((iconSide-w)/2, (iconSide-h)/2)
	out := image.NewRGBA(image.Rect(0, 0, iconSide, iconSide))
	src := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	// Each pixel of the square takes the source pixel it falls on: a picture this small has no detail to
	// lose by it.
	for y := 0; y < h; y++ {
		sy := min(b.Dy()-1, y*b.Dy()/h)
		for x := 0; x < w; x++ {
			sx := min(b.Dx()-1, x*b.Dx()/w)
			copy(out.Pix[(off.Y+y)*out.Stride+(off.X+x)*4:][:4], src.Pix[sy*src.Stride+sx*4:][:4])
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
