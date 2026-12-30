package mods

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSignedGrantRoundTripAndSecurityBoundaries(t *testing.T) {
	const secret = "super-secret-signing-key"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	expires := now.Add(15 * time.Minute)
	want := Grant{
		Version:       now.Format(time.RFC3339Nano),
		CallID:        "call-1234",
		InstanceID:    "inst-abcd",
		Expires:       expires,
		OriginHost:    "host-fp-1",
		OriginMachine: "agent-ops",
		Org:           "acme",
		Mod:           "standup",
		Can:           map[string]bool{"list": true, "chat": true, "repo:read": true},
		Depth:         2,
	}

	tok, err := SignGrant(secret, want, expires)
	if err != nil {
		t.Fatalf("SignGrant: %v", err)
	}
	if !strings.HasPrefix(tok, "cdx_") {
		t.Fatalf("token %q lacks cdx_ prefix", tok)
	}

	got, ok := VerifyGrant(secret, tok, now)
	if !ok {
		t.Fatal("valid token was rejected")
	}
	if got.Version != want.Version || got.CallID != want.CallID || got.InstanceID != want.InstanceID || !got.Expires.Equal(want.Expires) ||
		got.Org != want.Org || got.Mod != want.Mod || got.Depth != want.Depth ||
		got.OriginMachine != want.OriginMachine || got.OriginHost != want.OriginHost {
		t.Fatalf("verified grant = %+v, want %+v", got, want)
	}
	if len(got.Can) != len(want.Can) || !got.Can["list"] || !got.Can["chat"] || !got.Can["repo:read"] || got.Can["repo:write"] {
		t.Fatalf("verified can = %v, want %v", got.Can, want.Can)
	}

	// Expiry boundary: valid 1ms before expiry, rejected at and after expiry.
	if _, ok := VerifyGrant(secret, tok, expires.Add(-time.Millisecond)); !ok {
		t.Fatal("token rejected before expiry")
	}
	if _, ok := VerifyGrant(secret, tok, expires); ok {
		t.Fatal("token accepted at exact expiry")
	}
	if _, ok := VerifyGrant(secret, tok, expires.Add(time.Second)); ok {
		t.Fatal("expired token accepted")
	}

	// Wrong secret or empty secret must fail closed.
	if _, ok := VerifyGrant("other-secret", tok, now); ok {
		t.Fatal("token verified under wrong secret")
	}
	if _, ok := VerifyGrant("", tok, now); ok {
		t.Fatal("token verified under empty secret")
	}
	if _, err := SignGrant("", want, expires); err == nil {
		t.Fatal("SignGrant succeeded with empty secret")
	}

	// Tampering with payload (e.g., escalating capabilities or switching org) must fail.
	rest := strings.TrimPrefix(tok, "cdx_")
	payloadEnc, sigEnc, _ := strings.Cut(rest, ".")
	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadEnc)
	if err != nil {
		t.Fatal(err)
	}
	var tampered map[string]any
	if err := json.Unmarshal(rawPayload, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered["can"] = []string{"list", "repo:write"}
	tamperedRaw, _ := json.Marshal(tampered)
	tamperedTok := "cdx_" + base64.RawURLEncoding.EncodeToString(tamperedRaw) + "." + sigEnc
	if _, ok := VerifyGrant(secret, tamperedTok, now); ok {
		t.Fatal("tampered capability payload was accepted")
	}

	// Tampering with signature (first byte or trailing non-canonical bits) or format must fail.
	badSigFirst := "A" + sigEnc[1:]
	if badSigFirst == sigEnc {
		badSigFirst = "B" + sigEnc[1:]
	}
	badSigLast := sigEnc[:len(sigEnc)-1] + "A"
	if badSigLast == sigEnc {
		badSigLast = sigEnc[:len(sigEnc)-1] + "B"
	}
	for _, bad := range []string{
		"cdx_" + payloadEnc + "." + badSigFirst,
		"cdx_" + payloadEnc + "." + badSigLast,
		"cdx_" + payloadEnc,
		"cdx_." + sigEnc,
		"cdx_" + payloadEnc + "." + sigEnc + ".extra",
		"notcdx_" + payloadEnc + "." + sigEnc,
		"",
	} {
		if _, ok := VerifyGrant(secret, bad, now); ok {
			t.Fatalf("malformed or tampered token %q was accepted", bad)
		}
	}
}
