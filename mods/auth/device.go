package auth

import (
	"crypto/rand"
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

// The edge defaults to no-referrer, which can turn a form POST's Origin into
// "null". Keep same-origin submissions verifiable without leaking referrers off-site.
var page = template.Must(template.New("device").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="same-origin">
<title>Connect a machine</title>
<h1>Connect a machine</h1>
{{if .SignedIn}}<p>Enter the code shown by cdrop on your own machine. Only approve a request you started.</p>
<form method="post" action="/auth/device/approve">
<label>Device code <input name="code" required maxlength="16" placeholder="ABCD-EFGH" autocomplete="off"></label>
<button>Approve machine</button></form>
{{else}}{{range .Logins}}<p><a href="/auth/{{.Name}}/start?next=/auth/device">Sign in with {{.Name}}</a></p>{{else}}Sign-in unavailable.{{end}}{{end}}`))

func (cfg Config) devicePage(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	_, err := current(ctx, r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'")
	_ = page.Execute(w, args{"SignedIn": err == nil, "Logins": cfg.Logins})
}

func (cfg Config) deviceApprove(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != cfg.PublicURL {
		w.WriteHeader(403)
		return
	}
	c, err := current(ctx, r)
	if err != nil {
		w.WriteHeader(401)
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	form := media == "application/x-www-form-urlencoded"
	if form {
		if r.ParseForm() != nil {
			w.WriteHeader(400)
			return
		}
		in.Code = r.PostForm.Get("code")
	} else if !decode(r, &in) {
		w.WriteHeader(400)
		return
	}
	machine, err := one[string](ctx, "approve", args{"code": hash(plainCode(in.Code)), "person": c.PersonID})
	if err != nil {
		http.Error(w, "Invalid or expired code.", 400)
		return
	}
	if form {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "Approved "+machine+". Return to cdrop.")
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
