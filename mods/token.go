package mods

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

const tokenPrefix = "cdx_"

type tokenClaims struct {
	Version       string   `json:"v,omitempty"`
	CallID        string   `json:"cid,omitempty"`
	InstanceID    string   `json:"iid,omitempty"`
	Org           string   `json:"org"`
	Mod           string   `json:"mod"`
	Can           []string `json:"can,omitempty"`
	Depth         int      `json:"depth,omitempty"`
	OriginMachine string   `json:"om,omitempty"`
	OriginHost    string   `json:"oh,omitempty"`
	Exp           int64    `json:"exp"` // Unix milliseconds
}

// SignGrant mints a stateless HMAC-SHA256 signed mod token (cdx_<payload>.<sig>) valid until expires.
func SignGrant(secret string, g Grant, expires time.Time) (string, error) {
	if secret == "" {
		return "", errors.New("mods token secret is not configured")
	}
	if g.Org == "" || g.Mod == "" {
		return "", errors.New("mod token requires org and mod")
	}
	var can []string
	for k, ok := range g.Can {
		if ok {
			can = append(can, k)
		}
	}
	sort.Strings(can)
	raw, err := json.Marshal(tokenClaims{
		Version:       g.Version,
		CallID:        g.CallID,
		InstanceID:    g.InstanceID,
		Org:           g.Org,
		Mod:           g.Mod,
		Can:           can,
		Depth:         g.Depth,
		OriginMachine: g.OriginMachine,
		OriginHost:    g.OriginHost,
		Exp:           expires.UnixMilli(),
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	sig := signPayload(secret, payload)
	return tokenPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// VerifyGrant validates a signed cdx_ token against secret and checks its expiry against now.
func VerifyGrant(secret, tok string, now time.Time) (Grant, bool) {
	if secret == "" || !strings.HasPrefix(tok, tokenPrefix) {
		return Grant{}, false
	}
	rest := strings.TrimPrefix(tok, tokenPrefix)
	payload, sigEnc, ok := strings.Cut(rest, ".")
	if !ok || payload == "" || sigEnc == "" || strings.Contains(sigEnc, ".") {
		return Grant{}, false
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(sigEnc)
	if err != nil {
		return Grant{}, false
	}
	expected := signPayload(secret, payload)
	if !hmac.Equal(sig, expected) {
		return Grant{}, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil {
		return Grant{}, false
	}
	var claims tokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return Grant{}, false
	}
	if claims.Org == "" || claims.Mod == "" || claims.Depth < 0 || claims.Exp <= 0 {
		return Grant{}, false
	}
	if now.UnixMilli() >= claims.Exp {
		return Grant{}, false
	}
	can := make(map[string]bool, len(claims.Can))
	for _, c := range claims.Can {
		can[c] = true
	}
	return Grant{
		Version:       claims.Version,
		CallID:        claims.CallID,
		InstanceID:    claims.InstanceID,
		Expires:       time.UnixMilli(claims.Exp),
		OriginHost:    claims.OriginHost,
		OriginMachine: claims.OriginMachine,
		Org:           claims.Org,
		Mod:           claims.Mod,
		Can:           can,
		Depth:         claims.Depth,
	}, true
}

func signPayload(secret, payload string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}
