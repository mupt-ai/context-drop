package orgserver

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/storage"
)

// picture is a w by h image in one color, encoded as format (png, jpeg, or gif).
func picture(t *testing.T, format string, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// send makes a dashboard call with a raw body, as the page uploads a photo.
func (b *browser) send(method, path string, body []byte) (int, string) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.base+"/api/"+path, bytes.NewReader(body))
	req.Header.Set("X-Context-Drop", "web")
	req.Header.Set("Content-Type", "image/png")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// photoAt loads a photo as an <img> on the console's page does: same-origin, without the API header.
// site is what the browser says of where the request came from; empty says nothing.
func (b *browser) photoAt(url, site string, header ...string) (*http.Response, []byte) {
	b.t.Helper()
	req, _ := http.NewRequest("GET", b.base+url, nil)
	if site != "" {
		req.Header.Set("Sec-Fetch-Site", site)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

func personNamed(st webState, name string) Person {
	for _, p := range st.People {
		if p.Name == name {
			return p
		}
	}
	return Person{}
}

func machineNamed(st webState, name string) agentapi.MachineInfo {
	for _, m := range st.Machines {
		if m.Name == name {
			return m
		}
	}
	return agentapi.MachineInfo{}
}

func TestPeoplePutUpAndTakeDownTheirOwnPhoto(t *testing.T) {
	l := newLab(t)
	stranger, _ := signInAs(t, l.org, l.p, mallory)

	// A photo needs the API header like every other change, so another site can't put one up.
	req, _ := http.NewRequest("PUT", l.srv.URL+"/api/me/photo", bytes.NewReader(picture(t, "png", 8, 8, color.White)))
	if resp, err := l.ada.c.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an upload without the header: %v %v", resp.Status, err)
	}

	// What isn't a PNG or JPEG of a sensible size is turned away before anything is kept.
	big := append(picture(t, "png", 8, 8, color.White), make([]byte, photoUploadMax)...)
	for what, body := range map[string][]byte{
		"text":           []byte("not a picture"),
		"a GIF":          picture(t, "gif", 8, 8, color.White),
		"too wide":       picture(t, "png", photoSourceMax+1, 1, color.White),
		"a broken image": picture(t, "png", 64, 64, color.White)[:60],
		"nothing":        nil,
	} {
		if code, out := l.ada.send("PUT", "me/photo", body); code != http.StatusBadRequest || !strings.Contains(out, "bad_photo") {
			t.Errorf("uploading %s: %d %s", what, code, out)
		}
	}
	if code, _ := l.ada.send("PUT", "me/photo", big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("uploading more than %d bytes: %d", photoUploadMax, code)
	}
	if p := personNamed(l.state(l.ada), "Ada Lovelace"); p.Photo != "" {
		t.Fatalf("a refused upload left a photo: %q", p.Photo)
	}

	// A big photo is kept small, and only its pixels are: what trailed the image is gone.
	upload := append(picture(t, "jpeg", 1200, 600, color.RGBA{200, 40, 40, 255}), []byte("SECRET-TRAILER")...)
	if code, out := l.ada.send("PUT", "me/photo", upload); code != http.StatusOK {
		t.Fatalf("Ada's photo: %d %s", code, out)
	}
	url := personNamed(l.state(l.bob), "Ada Lovelace").Photo
	if url == "" || l.ada.me().User.Photo != url {
		t.Fatalf("Ada's photo in the org %q, and to her %q", url, l.ada.me().User.Photo)
	}
	resp, body := l.bob.photoAt(url, "same-origin")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("Bob loading Ada's photo: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("a photo may be shown off the console: %v", resp.Header)
	}
	if bytes.Contains(body, []byte("SECRET-TRAILER")) {
		t.Error("the photo kept what trailed the image")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil || format != "jpeg" || cfg.Width != photoSide || cfg.Height != photoSide/2 {
		t.Fatalf("the photo kept is %s %dx%d (%v)", format, cfg.Width, cfg.Height, err)
	}
	if again, _ := l.bob.photoAt(url, "same-origin", "If-None-Match", resp.Header.Get("ETag")); again.StatusCode != http.StatusNotModified {
		t.Errorf("loading an unchanged photo again: %d", again.StatusCode)
	}

	// Photos are for the console's own page, and for people who share an org with whoever is in them.
	for site, want := range map[string]int{"cross-site": http.StatusForbidden, "same-site": http.StatusForbidden, "": http.StatusForbidden} {
		if resp, _ := l.bob.photoAt(url, site); resp.StatusCode != want {
			t.Errorf("Ada's photo for a request from %q: %d", site, resp.StatusCode)
		}
	}
	if resp, _ := stranger.photoAt(url, "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Ada's photo for someone in no org with her: %d", resp.StatusCode)
	}
	if resp, _ := newBrowser(t, l.srv.URL).photoAt(url, "same-origin"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Ada's photo for someone signed out: %d", resp.StatusCode)
	}

	// A picture with see-through parts stays a PNG; a new photo is a new address.
	if code, _ := l.ada.send("PUT", "me/photo", picture(t, "png", 40, 40, color.NRGBA{0, 0, 255, 128})); code != http.StatusOK {
		t.Fatalf("Ada's second photo: %d", code)
	}
	second := personNamed(l.state(l.ada), "Ada Lovelace").Photo
	if second == url {
		t.Fatal("a new photo kept the old address")
	}
	if resp, body := l.bob.photoAt(second, "same-origin"); resp.Header.Get("Content-Type") != "image/png" || len(body) == 0 {
		t.Errorf("a see-through photo: %s", resp.Header.Get("Content-Type"))
	}

	// Only Ada takes hers down.
	if code, _ := l.bob.send("DELETE", "me/photo", nil); code != http.StatusNoContent {
		t.Fatalf("Bob taking down his own (none): %d", code)
	}
	if personNamed(l.state(l.bob), "Ada Lovelace").Photo != second {
		t.Fatal("Bob took Ada's photo down")
	}
	if code, _ := l.ada.send("DELETE", "me/photo", nil); code != http.StatusNoContent {
		t.Fatalf("Ada taking hers down: %d", code)
	}
	if p := personNamed(l.state(l.bob), "Ada Lovelace"); p.Photo != "" {
		t.Errorf("Ada's photo after she took it down: %q", p.Photo)
	}
	if resp, _ := l.bob.photoAt(second, "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("loading a photo that was taken down: %d", resp.StatusCode)
	}
}

func TestAMachinesPhotoIsChosenByWhoeverManagesIt(t *testing.T) {
	l := newLab(t)
	stranger, _ := signInAs(t, l.org, l.p, mallory)
	l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.add(l.invite(l.bob), &fakeMachine{name: "devbox"}, agentapi.AcceptOrg)
	waitFor(t, "both machines", func() bool { return len(l.state(l.ada).Machines) == 2 })
	bobID := personNamed(l.state(l.ada), "Bob").ID
	strangerID := stranger.me().User.ID

	// By default a machine shows a computer. An owner manages every machine, a member the ones they added.
	st := l.state(l.bob)
	if m := machineNamed(st, "laptop"); m.Photo != "" || m.PhotoSource != "" || m.PhotoEditable {
		t.Fatalf("laptop for Bob: %+v", m)
	}
	if m := machineNamed(st, "devbox"); !m.PhotoEditable {
		t.Fatalf("devbox for Bob, who added it: %+v", m)
	}
	shot := picture(t, "png", 64, 64, color.RGBA{10, 120, 60, 255})
	if code, _ := l.bob.send("PUT", "machines/laptop/photo?org=lab", shot); code != http.StatusForbidden {
		t.Errorf("Bob uploading laptop's photo: %d", code)
	}
	if code := l.bob.call("POST", "machines/laptop/photo?org=lab", true, map[string]string{"person": bobID}, nil); code != http.StatusForbidden {
		t.Errorf("Bob putting himself on laptop: %d", code)
	}
	if code := l.bob.call("DELETE", "machines/laptop/photo?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Errorf("Bob resetting laptop's photo: %d", code)
	}
	if code, _ := stranger.send("PUT", "machines/laptop/photo?org=lab", shot); code != http.StatusForbidden {
		t.Errorf("someone outside the org uploading laptop's photo: %d", code)
	}
	if code, _ := l.ada.send("PUT", "machines/nowhere/photo?org=lab", shot); code != http.StatusNotFound {
		t.Errorf("a photo for a machine that isn't there: %d", code)
	}
	if code, _ := l.bob.send("PUT", "machines/devbox/photo?org=lab", shot); code != http.StatusOK {
		t.Errorf("Bob uploading devbox's photo: %d", code)
	}
	if code, _ := l.ada.send("PUT", "machines/laptop/photo?org=lab", []byte("<svg/>")); code != http.StatusBadRequest {
		t.Errorf("an SVG for laptop: %d", code)
	}

	// An uploaded photo is the machine's own, shown to the org and nobody else.
	if code, _ := l.ada.send("PUT", "machines/laptop/photo?org=lab", shot); code != http.StatusOK {
		t.Fatalf("Ada uploading laptop's photo: %d", code)
	}
	m := machineNamed(l.state(l.bob), "laptop")
	if m.PhotoSource != photoUploaded || !strings.HasPrefix(m.Photo, "/api/photos/machines/laptop?org=lab&v=") {
		t.Fatalf("laptop after an upload: %+v", m)
	}
	if resp, body := l.bob.photoAt(m.Photo, "same-origin"); resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Errorf("Bob loading laptop's photo: %d", resp.StatusCode)
	}
	if resp, _ := stranger.photoAt(m.Photo, "same-origin"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("someone outside the org loading laptop's photo: %d", resp.StatusCode)
	}
	if resp, _ := l.bob.photoAt(m.Photo, "cross-site"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("laptop's photo for another site: %d", resp.StatusCode)
	}

	// A machine can show someone in the org, and follows their photo as it changes.
	if code := l.ada.call("POST", "machines/laptop/photo?org=lab", true, map[string]string{"person": strangerID}, nil); code != http.StatusNotFound {
		t.Errorf("putting someone outside the org on laptop: %d", code)
	}
	if code := l.ada.call("POST", "machines/laptop/photo?org=lab", true, map[string]string{"person": bobID}, nil); code != http.StatusOK {
		t.Fatalf("Ada putting Bob on laptop: %d", code)
	}
	if m := machineNamed(l.state(l.ada), "laptop"); m.PhotoSource != photoFromPerson || m.PhotoPerson != bobID || m.Photo != "" {
		t.Fatalf("laptop following Bob, who has no photo: %+v", m)
	}
	for i, c := range []color.Color{color.Black, color.White} {
		if code, _ := l.bob.send("PUT", "me/photo", picture(t, "jpeg", 32, 32, c)); code != http.StatusOK {
			t.Fatalf("Bob's photo %d: %d", i, code)
		}
		st := l.state(l.ada)
		if got, want := machineNamed(st, "laptop").Photo, personNamed(st, "Bob").Photo; got == "" || got != want {
			t.Fatalf("laptop shows %q after Bob's photo %d, his is %q", got, i, want)
		}
	}
	if resp, _ := l.ada.photoAt("/api/photos/machines/laptop?org=lab", "same-origin"); resp.StatusCode != http.StatusOK {
		t.Errorf("laptop's own address while it follows Bob: %d", resp.StatusCode)
	}

	// Once Bob leaves, laptop shows a computer again, and won't follow him if he comes back.
	if code := l.bob.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Bob leaving: %d", code)
	}
	if m := machineNamed(l.state(l.ada), "laptop"); m.Photo != "" || m.PhotoSource != "" || m.PhotoPerson != "" {
		t.Fatalf("laptop after Bob left: %+v", m)
	}
	if resp, _ := l.ada.photoAt("/api/photos/machines/laptop?org=lab", "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("laptop's photo after Bob left: %d", resp.StatusCode)
	}

	// Back to a computer, and a removed machine takes its photo with it.
	if code, _ := l.ada.send("PUT", "machines/devbox/photo?org=lab", shot); code != http.StatusOK {
		t.Fatalf("Ada, an owner, uploading devbox's photo: %d", code)
	}
	if code := l.ada.call("DELETE", "machines/devbox/photo?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("resetting devbox's photo: %d", code)
	}
	if m := machineNamed(l.state(l.ada), "devbox"); m.Photo != "" || m.PhotoSource != "" {
		t.Fatalf("devbox after a reset: %+v", m)
	}
	if code, _ := l.ada.send("PUT", "machines/laptop/photo?org=lab", shot); code != http.StatusOK {
		t.Fatal(code)
	}
	if code := l.ada.call("DELETE", "machines/laptop?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing laptop: %d", code)
	}
	if refs, err := l.server.store.machinePhotos("lab"); err != nil || len(refs) != 0 {
		t.Fatalf("photos kept after laptop was removed: %v %v", refs, err)
	}

	// Deleting the org takes every machine's photo, and nobody's own.
	if code, _ := l.ada.send("PUT", "machines/devbox/photo?org=lab", shot); code != http.StatusOK {
		t.Fatal(code)
	}
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("deleting lab: %d", code)
	}
	var n int
	if err := l.server.store.db.QueryRow(`SELECT count(*) FROM machine_photos WHERE org = ?`, "lab").Scan(&n); err != nil || n != 0 {
		t.Fatalf("machine photos after the org was deleted: %d %v", n, err)
	}
	if v := l.server.store.userPhotoVersion(bobID); v == "" {
		t.Error("deleting an org took Bob's own photo")
	}
}

func TestAMachinesSessionChangesOnlyItsOwnPhoto(t *testing.T) {
	o := newOrg(t)
	laptop := o.join(&fakeMachine{name: "laptop"})
	o.join(&fakeMachine{name: "devbox"})
	link, err := laptop.WebLogin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, o.srv.URL)
	if code := b.call("POST", "session", true, map[string]string{"token": strings.TrimPrefix(link, o.srv.URL+"/#login=")}, nil); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	shot := picture(t, "jpeg", 16, 16, color.White)
	if code, _ := b.send("PUT", "me/photo", shot); code != http.StatusForbidden {
		t.Errorf("a machine's session putting up a person's photo: %d", code)
	}
	if code, _ := b.send("PUT", "machines/devbox/photo", shot); code != http.StatusForbidden {
		t.Errorf("laptop's session uploading devbox's photo: %d", code)
	}
	if code, _ := b.send("PUT", "machines/laptop/photo", shot); code != http.StatusOK {
		t.Fatalf("laptop's session uploading its own photo: %d", code)
	}
	var st webState
	b.call("GET", "state", true, nil, &st)
	m := machineNamed(st, "laptop")
	if !m.PhotoEditable || machineNamed(st, "devbox").PhotoEditable || m.Photo == "" {
		t.Fatalf("the machines for laptop's session: %+v", st.Machines)
	}
	if resp, _ := b.photoAt(m.Photo, "same-origin"); resp.StatusCode != http.StatusOK {
		t.Errorf("laptop's session loading its photo: %d", resp.StatusCode)
	}
}

func TestShrinkKeepsTheShapeAndAveragesColor(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1000, 10))
	for x := 0; x < 1000; x++ {
		for y := 0; y < 10; y++ {
			v := uint8(0)
			if x%2 == 0 {
				v = 255
			}
			src.Set(x, y, color.RGBA{v, v, v, 255})
		}
	}
	out := shrink(src, 100)
	if b := out.Bounds(); b.Dx() != 100 || b.Dy() != 1 {
		t.Fatalf("shrunk to %v", b)
	}
	if c := out.RGBAAt(50, 0); c.R < 120 || c.R > 135 || c.A != 255 {
		t.Errorf("black and white stripes average to %v", c)
	}
	if small := shrink(image.NewRGBA(image.Rect(5, 5, 25, 15)), 100); small.Bounds().Dx() != 20 || small.Bounds().Dy() != 10 {
		t.Errorf("a small picture became %v", small.Bounds())
	}
}

func TestOwnersChooseTheOrgsPhoto(t *testing.T) {
	l := newLab(t)
	stranger, _ := signInAs(t, l.org, l.p, mallory)
	shot := picture(t, "png", 900, 300, color.RGBA{30, 90, 160, 255})

	if code, _ := l.bob.send("PUT", "org/photo?org=lab", shot); code != http.StatusForbidden {
		t.Errorf("a member uploading the org's photo: %d", code)
	}
	if code, _ := stranger.send("PUT", "org/photo?org=lab", shot); code != http.StatusForbidden {
		t.Errorf("someone outside the org uploading its photo: %d", code)
	}
	if code, _ := l.ada.send("PUT", "org/photo?org=lab", []byte("GIF89a")); code != http.StatusBadRequest {
		t.Errorf("a broken photo for the org: %d", code)
	}
	if st := l.state(l.bob); st.OrgPhoto != "" || l.bob.me().Orgs[0].Photo != "" {
		t.Fatalf("an org with no photo shows %q", st.OrgPhoto)
	}
	if code, _ := l.ada.send("PUT", "org/photo?org=lab", shot); code != http.StatusOK {
		t.Fatalf("Ada uploading lab's photo: %d", code)
	}
	url := l.state(l.bob).OrgPhoto
	if url == "" || l.bob.me().Orgs[0].Photo != url {
		t.Fatalf("lab's photo in its state %q and the org list %q", url, l.bob.me().Orgs[0].Photo)
	}
	resp, body := l.bob.photoAt(url, "same-origin")
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(body)); resp.StatusCode != http.StatusOK || err != nil || cfg.Width != photoSide {
		t.Fatalf("Bob loading lab's photo: %d %v %+v", resp.StatusCode, err, cfg)
	}
	if resp, _ := stranger.photoAt(url, "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("lab's photo for someone outside it: %d", resp.StatusCode)
	}
	if resp, _ := l.bob.photoAt(url, "cross-site"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("lab's photo for another site: %d", resp.StatusCode)
	}
	if code := l.bob.call("DELETE", "org/photo?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Errorf("a member taking the org's photo down: %d", code)
	}
	if code := l.ada.call("DELETE", "org/photo?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Ada taking lab's photo down: %d", code)
	}
	if st := l.state(l.bob); st.OrgPhoto != "" {
		t.Fatalf("lab's photo after it was taken down: %q", st.OrgPhoto)
	}

	// A deleted org takes its photo; whoever takes the name next starts without one.
	l.ada.send("PUT", "org/photo?org=lab", shot)
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("deleting lab: %d", code)
	}
	if _, found, _ := l.server.store.orgPhoto("lab"); found {
		t.Fatal("the deleted org's photo was kept")
	}
}

func TestAMachineCanShowALaptopOrAServer(t *testing.T) {
	l := newLab(t)
	stranger, _ := signInAs(t, l.org, l.p, mallory)
	l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.add(l.invite(l.ada), &fakeMachine{name: "rack"}, agentapi.AcceptOrg)
	waitFor(t, "both machines", func() bool { return len(l.state(l.ada).Machines) == 2 })
	pick := func(b *browser, machine string, in any) (int, map[string]string) {
		var out map[string]string
		return b.call("POST", "machines/"+machine+"/photo?org=lab", true, in, &out), out
	}

	// Only whoever manages the machine picks a drawing, and only one that exists, asked for plainly.
	if code, _ := pick(l.bob, "rack", map[string]string{"preset": "server"}); code != http.StatusForbidden {
		t.Errorf("Bob, who didn't add rack, picking its drawing: %d", code)
	}
	if code, _ := pick(stranger, "rack", map[string]string{"preset": "server"}); code != http.StatusForbidden {
		t.Errorf("someone outside the org picking rack's drawing: %d", code)
	}
	bobID := personNamed(l.state(l.ada), "Bob").ID
	for what, in := range map[string]any{
		"an unknown preset":       map[string]string{"preset": "toaster"},
		"an empty preset":         map[string]string{"preset": ""},
		"a preset that isn't one": map[string]any{"preset": 7},
		"a preset and a person":   map[string]string{"preset": "server", "person": bobID},
		"an unknown field":        map[string]string{"preset": "server", "color": "red"},
		"nothing":                 map[string]string{},
	} {
		if code, _ := pick(l.ada, "rack", in); code != http.StatusBadRequest {
			t.Errorf("%s: %d", what, code)
		}
	}
	if m := machineNamed(l.state(l.ada), "rack"); m.PhotoSource != "" || m.Photo != "" {
		t.Fatalf("a refused pick changed rack: %+v", m)
	}

	// A drawing is kept as its name: the page draws it, so there is no photo to load.
	if code, out := pick(l.ada, "rack", map[string]string{"preset": "server"}); code != http.StatusOK || out["photo_source"] != "server" {
		t.Fatalf("Ada picking a server for rack: %d %v", code, out)
	}
	if code, _ := pick(l.ada, "laptop", map[string]string{"preset": "laptop"}); code != http.StatusOK {
		t.Fatalf("Ada picking a laptop for laptop: %d", code)
	}
	st := l.state(l.bob)
	for name, want := range map[string]string{"rack": "server", "laptop": "laptop"} {
		if m := machineNamed(st, name); m.PhotoSource != want || m.Photo != "" || m.PhotoPerson != "" {
			t.Errorf("%s for Bob: %+v", name, m)
		}
	}
	if resp, _ := l.bob.photoAt("/api/photos/machines/rack?org=lab", "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("loading a drawing as a photo: %d", resp.StatusCode)
	}

	// A drawing gives way to a person, an upload, or the computer, and back.
	if code, _ := l.bob.send("PUT", "me/photo", picture(t, "jpeg", 16, 16, color.Black)); code != http.StatusOK {
		t.Fatal(code)
	}
	if code, _ := pick(l.ada, "rack", map[string]string{"person": bobID}); code != http.StatusOK {
		t.Fatalf("rack following Bob: %d", code)
	}
	if m := machineNamed(l.state(l.ada), "rack"); m.PhotoSource != photoFromPerson || m.Photo == "" {
		t.Fatalf("rack after following Bob: %+v", m)
	}
	if code, _ := l.ada.send("PUT", "machines/rack/photo?org=lab", picture(t, "png", 16, 16, color.White)); code != http.StatusOK {
		t.Fatal(code)
	}
	if code, _ := pick(l.ada, "rack", map[string]string{"preset": "server"}); code != http.StatusOK {
		t.Fatal(code)
	}
	if m := machineNamed(l.state(l.ada), "rack"); m.PhotoSource != "server" || m.Photo != "" {
		t.Fatalf("rack back on a drawing after an upload: %+v", m)
	}
	if code := l.ada.call("DELETE", "machines/rack/photo?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if m := machineNamed(l.state(l.ada), "rack"); m.PhotoSource != "" {
		t.Fatalf("rack after a reset: %+v", m)
	}

	// A drawing survives a restart of the server, and goes with the machine.
	other := newOrgOn(t, l.server.store)
	if refs, _ := other.server.store.machinePhotos("lab"); refs["laptop"].source != "laptop" {
		t.Fatalf("laptop's drawing on another server: %+v", refs)
	}
	if code := l.ada.call("DELETE", "machines/laptop?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if refs, _ := l.server.store.machinePhotos("lab"); len(refs) != 0 {
		t.Fatalf("photos kept after laptop was removed: %+v", refs)
	}
}

// A photo's picture is an object in storage, and the row names it; a replaced or removed photo's
// object goes, and so do a machine's and an org's when they do.
func TestPhotosAreKeptAsObjects(t *testing.T) {
	st, err := OpenStore(testDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	objects := storage.NewMemoryObjects()
	st.SetObjects(objects)
	keys := func(want int) {
		t.Helper()
		if got := objects.Keys(); len(got) != want {
			t.Fatalf("objects = %v, want %d", got, want)
		}
	}
	shot := func(c color.Color) photo {
		p, err := cleanPhoto(picture(t, "png", 8, 8, c))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	token, err := st.CreateOrg("lab")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.Join(token, "box"); err != nil {
		t.Fatal(err)
	}

	first := shot(color.White)
	if err := st.SetUserPhoto("u1", first); err != nil {
		t.Fatal(err)
	}
	keys(1)
	var ref string
	if err := st.db.QueryRow(`SELECT ref FROM user_photos WHERE user_id = ?`, "u1").Scan(&ref); err != nil || ref != photoKey(first) {
		t.Fatalf("the row names %q (%v), want %q", ref, err, photoKey(first))
	}
	if p, ok, err := st.userPhoto("u1"); err != nil || !ok || !bytes.Equal(p.Data, first.Data) {
		t.Fatalf("read back: %v %v", ok, err)
	}
	if err := st.SetUserPhoto("u1", shot(color.Black)); err != nil {
		t.Fatal(err)
	}
	keys(1) // the first is gone
	if err := st.RemoveUserPhoto("u1"); err != nil {
		t.Fatal(err)
	}
	keys(0)

	// A row whose object is gone is no photo, not an error.
	if err := st.SetUserPhoto("u1", first); err != nil {
		t.Fatal(err)
	}
	_ = objects.DeleteObject(t.Context(), photoKey(first))
	if _, ok, err := st.userPhoto("u1"); ok || err != nil {
		t.Fatalf("a missing object = %v %v", ok, err)
	}

	if err := st.SetMachinePhoto("lab", "box", shot(color.White)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMachinePreset("lab", "box", "server"); err != nil {
		t.Fatal(err)
	}
	keys(0) // a drawing keeps no object
	if err := st.SetMachinePhoto("lab", "box", shot(color.White)); err != nil {
		t.Fatal(err)
	}
	if err := st.Leave("lab", "box"); err != nil {
		t.Fatal(err)
	}
	keys(0)

	// A machine that isn't there keeps nothing.
	if err := st.SetMachinePhoto("lab", "box", shot(color.White)); err == nil {
		t.Fatal("a photo for a machine that left")
	}
	keys(0)

	if err := st.SetOrgPhoto("lab", shot(color.White)); err != nil {
		t.Fatal(err)
	}
	keys(1)
	if _, err := st.DeleteOrg("lab"); err != nil {
		t.Fatal(err)
	}
	keys(0)
}
