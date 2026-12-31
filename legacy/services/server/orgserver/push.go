package orgserver

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/services/server/db"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
)

// Web Push, which notifies a person in a browser with no page of the console open. The browser gives an endpoint
// at its maker's push service, and keys that only it can read a message with (RFC 8291). The server signs each
// request with its own key (VAPID, RFC 8292), which the browser was told when it subscribed.

const pushSchema = `
CREATE TABLE IF NOT EXISTS push_key (
	id INTEGER PRIMARY KEY,
	sealed TEXT NOT NULL
)`

const (
	// pushShown is how much of a message a push carries, in characters.
	pushShown = 160
	// pushTTL is how long a push service holds a push for a browser that is off.
	pushTTL = 24 * time.Hour
	// pushRecord is the size of the one encrypted record a push is: the most every push service takes.
	pushRecord = 4096
)

var b64 = base64.RawURLEncoding

// pushClient reaches push services: public addresses only, since a person's browser names them, and never
// where one redirects.
func pushClient() *http.Client {
	c := *mcpremote.NewClient(false).HTTP
	c.Timeout = 10 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// subscription is a browser's, as it gives it (PushSubscription.toJSON).
type subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// parse returns the subscription's key and secret, or why it is not one.
func (sub subscription) parse() (key *ecdh.PublicKey, auth []byte, err error) {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, nil, errors.New("the push endpoint is not an https address")
	}
	raw, err := b64.DecodeString(strings.TrimRight(sub.Keys.P256dh, "="))
	if err == nil {
		key, err = ecdh.P256().NewPublicKey(raw)
	}
	if err != nil {
		return nil, nil, errors.New("the push subscription's key is not one")
	}
	if auth, err = b64.DecodeString(strings.TrimRight(sub.Keys.Auth, "=")); err != nil || len(auth) != 16 {
		return nil, nil, errors.New("the push subscription's secret is not one")
	}
	return key, auth, nil
}

// sealSubscription is a browser's subscription as a link keeps it.
func (s *Server) sealSubscription(sub subscription) (string, error) {
	if _, err := s.pushKey(); err != nil {
		return "", err
	}
	if _, _, err := sub.parse(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(sub)
	if err != nil {
		return "", err
	}
	return s.store.Seal(string(raw))
}

// vapidKey is the key the server signs its pushes with, one for every server sharing the database.
type vapidKey struct{ *ecdsa.PrivateKey }

// public is the key as a browser subscribes with it: an uncompressed point.
func (k vapidKey) public() string {
	point, _ := k.PublicKey.Bytes()
	return b64.EncodeToString(point)
}

// pushKey is the server's push key, made the first time it is asked for. Its error says why this server cannot
// notify a browser: a page not on https cannot subscribe, and with no token key there is nothing to seal with.
func (s *Server) pushKey() (vapidKey, error) {
	if !strings.HasPrefix(s.consoleBase(), "https://") {
		return vapidKey{}, errors.New("browser notifications need the server's base URL, on https")
	}
	return s.store.pushKey()
}

func (s *Store) pushKey() (vapidKey, error) {
	var sealed string
	read := func() error { return s.db.QueryRow(`SELECT sealed FROM push_key WHERE id = 1`).Scan(&sealed) }
	if err := read(); err != nil && !db.NoRows(err) {
		return vapidKey{}, err
	} else if err != nil {
		made, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return vapidKey{}, err
		}
		der, err := x509.MarshalECPrivateKey(made)
		if err != nil {
			return vapidKey{}, err
		}
		mine, err := s.Seal(string(der))
		if err != nil {
			return vapidKey{}, errors.New("browser notifications need the server's token key (CONTEXT_DROP_TOKEN_KEY)")
		}
		if err := s.exec(`INSERT INTO push_key VALUES (1, ?) ON CONFLICT (id) DO NOTHING`, mine); err != nil {
			return vapidKey{}, err
		}
		if err := read(); err != nil { // another server may have made it first
			return vapidKey{}, err
		}
	}
	der, err := s.Unseal(sealed)
	if err != nil {
		return vapidKey{}, errors.New("browser notifications need the token key the server had when they were set up")
	}
	key, err := x509.ParseECPrivateKey([]byte(der))
	return vapidKey{key}, err
}

// authorize is the Authorization header that says a push to endpoint is from this server, whose operator is
// found at contact.
func (k vapidKey) authorize(endpoint, contact string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": now.Add(12 * time.Hour).Unix(), "sub": contact})
	if err != nil {
		return "", err
	}
	token := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(token))
	r, sig, err := ecdsa.Sign(rand.Reader, k.PrivateKey, sum[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	sig.FillBytes(signature[32:])
	return "vapid t=" + token + "." + b64.EncodeToString(signature) + ", k=" + k.public(), nil
}

// encryptPush encrypts text for a browser: one aes128gcm record (RFC 8188) under a key agreed between the
// browser's and ours, which is for this message alone, as is salt (RFC 8291).
func encryptPush(text []byte, browser *ecdh.PublicKey, auth []byte, ours *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	shared, err := ours.ECDH(browser)
	if err != nil {
		return nil, err
	}
	from := ours.PublicKey().Bytes()
	secret, err := hkdf.Key(sha256.New, shared, auth, "WebPush: info\x00"+string(browser.Bytes())+string(from), 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	head := slices.Concat(salt, binary.BigEndian.AppendUint32(nil, pushRecord), []byte{byte(len(from))}, from)
	return gcm.Seal(head, nonce, append(slices.Clone(text), 2), nil), nil // 2 ends the last record
}

// push notifies a browser. It carries who sent the message, its start, and its ID, nothing else. A browser that
// has unsubscribed loses its link.
func (s *Server) push(ctx context.Context, l Link, n notice) error {
	raw, err := s.store.Unseal(l.sealed)
	if err != nil {
		return err
	}
	var sub subscription
	if err := json.Unmarshal([]byte(raw), &sub); err != nil {
		return err
	}
	browser, auth, err := sub.parse()
	if err != nil {
		return err
	}
	n.From, n.Text = clip(n.From, 80), clip(n.Text, pushShown)
	text, err := json.Marshal(n)
	if err != nil {
		return err
	}
	ours, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	body, err := encryptPush(text, browser, auth, ours, salt)
	if err != nil {
		return err
	}
	key, err := s.pushKey()
	if err != nil {
		return err
	}
	signed, err := key.authorize(sub.Endpoint, s.consoleBase(), time.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", signed)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", fmt.Sprint(int(pushTTL.Seconds())))
	req.Header.Set("Urgency", "high")
	res, err := s.Push.Do(req)
	if err != nil {
		return errors.New("the browser's push service could not be reached")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		if err := s.store.exec(`DELETE FROM links WHERE id = ?`, l.ID); err != nil {
			return err
		}
		return errors.New("this browser no longer takes notifications")
	case res.StatusCode/100 != 2:
		return fmt.Errorf("the browser's push service answered %d", res.StatusCode)
	}
	return nil
}
