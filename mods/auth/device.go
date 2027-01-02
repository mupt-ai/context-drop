package auth

import (
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"html/template"
	"io"
	"mime"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, out any) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return media == "application/json" && d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}

func deviceCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var b [8]byte
	rand.Read(b[:])
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}
func plainCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
}

func (cfg Config) deviceStart(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Machine string `json:"machine"`
	}
	if !decode(r, &in) || !identifier.MatchString(in.Machine) {
		w.WriteHeader(400)
		return
	}
	code, poll := deviceCode(), "cdd_"+secret()
	_, err := storage.Query[string](ctx, "start", args{"code": hash(plainCode(code)), "poll": hash(poll), "machine": in.Machine})
	if err != nil {
		w.WriteHeader(503)
		return
	}
	respond(w, args{"code": code, "poll": poll, "verification_uri": cfg.PublicURL + "/auth/device", "expires_in": 600})
}

//go:embed device.html
var deviceHTML string

var page = template.Must(template.New("device").Parse(deviceHTML))

func (cfg Config) renderDevice(w http.ResponseWriter, status int, signedIn bool, machine, problem string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; font-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = page.Execute(w, args{"SignedIn": signedIn, "Logins": cfg.Logins, "Machine": machine, "Problem": problem})
}

func (cfg Config) devicePage(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	_, err := current(ctx, r)
	cfg.renderDevice(w, http.StatusOK, err == nil, "", "")
}

func (cfg Config) deviceApprove(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	form := media == "application/x-www-form-urlencoded"
	if r.Header.Get("Origin") != cfg.PublicURL {
		if form {
			cfg.renderDevice(w, 403, false, "", "We couldn’t verify this request. Reopen the link from your terminal.")
			return
		}
		w.WriteHeader(403)
		return
	}
	c, err := current(ctx, r)
	if err != nil {
		if form {
			cfg.renderDevice(w, 401, false, "", "Your session expired. Sign in again to continue.")
			return
		}
		w.WriteHeader(401)
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if form {
		if r.ParseForm() != nil {
			cfg.renderDevice(w, 400, true, "", "Enter the code again.")
			return
		}
		in.Code = r.PostForm.Get("code")
	} else if !decode(r, &in) {
		w.WriteHeader(400)
		return
	}
	machine, err := one[string](ctx, "approve", args{"code": hash(plainCode(in.Code)), "person": c.PersonID})
	if err != nil {
		if form {
			cfg.renderDevice(w, 400, true, "", "Invalid or expired code. Check your terminal or rerun your original command for a new code.")
			return
		}
		http.Error(w, "Invalid or expired code.", 400)
		return
	}
	if form {
		cfg.renderDevice(w, 200, true, machine, "")
		return
	}
	respond(w, args{"machine": machine})
}

func devicePoll(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Poll string `json:"poll"`
	}
	if !decode(r, &in) || in.Poll == "" {
		w.WriteHeader(400)
		return
	}
	token := "cdm_" + secret()
	out, err := one[args](ctx, "poll", args{"poll": hash(in.Poll), "digest": hash(token)})
	if err != nil {
		w.WriteHeader(409)
		return
	}
	if out["approved"] == true {
		out["credential"] = token
	}
	respond(w, out)
}
