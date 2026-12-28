package orgserver

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// The example of RFC 8291, appendix A.
func TestAPushIsEncryptedAsTheStandardSays(t *testing.T) {
	bytes := func(s string) []byte {
		b, err := b64.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ours, err := ecdh.P256().NewPrivateKey(bytes("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := ecdh.P256().NewPublicKey(bytes("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := encryptPush([]byte("When I grow up, I want to be a watermelon"), browser, bytes("BTBZMqHH6r4Tts7J_aSIgg"), ours, bytes("DGv6ra1nlYgDCS1FRnbzlw"))
	const want = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if err != nil || b64.EncodeToString(got) != want {
		t.Errorf("encrypted to %s, %v", b64.EncodeToString(got), err)
	}
}

// A browser is told who a message is from, how it starts, and its ID, in a request only this server could have
// signed. One that has unsubscribed loses its link; a push service's redirect is not followed, and an address
// inside the server's own network is not reached.
func TestABrowserIsNotified(t *testing.T) {
	l := newLab(t)
	l.server.store.SetSealKey("test")
	var got []*http.Request
	var bodies [][]byte
	answer := http.StatusCreated
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got, bodies = append(got, r), append(bodies, body)
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(answer)
	}))
	t.Cleanup(service.Close)
	public := l.server.Push
	l.server.Push = &http.Client{Transport: service.Client().Transport, CheckRedirect: public.CheckRedirect}

	browserKey, _ := ecdh.P256().GenerateKey(rand.Reader)
	in := map[string]any{"channel": "browser", "label": "Laptop", "subscription": map[string]any{"endpoint": service.URL + "/push/1",
		"keys": map[string]string{"p256dh": b64.EncodeToString(browserKey.PublicKey().Bytes()), "auth": b64.EncodeToString(make([]byte, 16))}}}
	add := func() int { return l.ada.call("POST", "links?org=lab", true, in, nil) }

	// Not on a server whose console is not on https, where no browser could subscribe.
	if code := add(); code != http.StatusBadRequest {
		t.Fatalf("add a browser with no https address: %d", code)
	}
	l.server.PublicURL = "https://drop.example.com"
	l.server.ConsoleURL = ""
	if code := add(); code != http.StatusCreated || len(got) != 1 || got[0].Header.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("add a browser: %d, %d pushes", code, len(got))
	}

	key, err := l.server.pushKey()
	if err != nil {
		t.Fatal(err)
	}
	header, _ := strings.CutPrefix(got[0].Header.Get("Authorization"), "vapid t=")
	token, k, _ := strings.Cut(header, ", k=")
	signed, sig, _ := strings.Cut(token[strings.Index(token, ".")+1:], ".")
	raw, _ := b64.DecodeString(sig)
	sum := sha256.Sum256([]byte(token[:strings.LastIndex(token, ".")]))
	claims, _ := b64.DecodeString(signed)
	var said struct {
		Aud, Sub string
		Exp      int64
	}
	_ = json.Unmarshal(claims, &said)
	if k != key.public() || len(raw) != 64 || !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:])) ||
		said.Aud != service.URL || said.Sub != "https://drop.example.com" || said.Exp < time.Now().Unix() || said.Exp > time.Now().Add(24*time.Hour).Unix() {
		t.Errorf("signed %s: %+v", header, said)
	}

	link := l.links(l.ada)[0]
	if _, err := l.server.store.db.Exec(`UPDATE links SET verified = 1`); err != nil {
		t.Fatal(err)
	}
	a, err := l.server.personAuthor(nil, "lab", l.bob.me().User.ID)
	if err != nil {
		t.Fatal(err)
	}
	send := func() (via string, reason string) {
		t.Helper()
		sent, perr := l.server.sendTo(t.Context(), a, "ada", Message{Text: "the deploy is ready " + strings.Repeat("x", 500)}, "")
		if perr != nil {
			t.Fatal(perr)
		}
		return sent.Results[0].Via, sent.Results[0].Reason
	}
	if via, _ := send(); via != "browser" {
		t.Fatalf("sent over %q", via)
	}
	// Adding it again tests the link there is.
	before := l.links(l.ada)
	if code := add(); code != http.StatusCreated || !slices.Equal(l.links(l.ada), before) {
		t.Fatalf("add the browser again: %d, %+v", code, l.links(l.ada))
	}
	got, bodies = got[:2], bodies[:2]
	if n := len(bodies[1]); n > 500 {
		t.Errorf("a push of %d bytes carries more than the start of the message", n)
	}
	answer = http.StatusFound
	if via, reason := send(); via != "" || reason == "" || len(got) != 3 {
		t.Errorf("a redirect: via %q, %q, %d requests", via, reason, len(got))
	}
	answer = http.StatusGone
	if via, _ := send(); via != "" || len(l.links(l.ada)) != 0 {
		t.Errorf("once unsubscribed: via %q, links %+v", via, l.links(l.ada))
	}

	l.server.Push = public
	if err := l.server.push(t.Context(), Link{ID: link.ID, sealed: sealed(t, l.server, service.URL, browserKey)}, notice{Text: "hi"}); err == nil {
		t.Error("the server called an address inside its own network")
	}
	if len(got) != 4 {
		t.Errorf("%d requests", len(got))
	}
	in["subscription"].(map[string]any)["endpoint"] = "http://push.example.com/1"
	if code := add(); code != http.StatusBadRequest {
		t.Errorf("an endpoint not on https: %d", code)
	}
}

func sealed(t *testing.T, s *Server, endpoint string, key *ecdh.PrivateKey) string {
	t.Helper()
	sub := subscription{Endpoint: endpoint}
	sub.Keys.P256dh, sub.Keys.Auth = b64.EncodeToString(key.PublicKey().Bytes()), b64.EncodeToString(make([]byte, 16))
	address, err := s.sealSubscription(sub)
	if err != nil {
		t.Fatal(err)
	}
	return address
}
