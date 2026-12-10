package slack

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Sealer encrypts and decrypts secrets at rest (bot tokens, client secrets, signing secrets,
// configuration refresh tokens, and OAuth state parameters).
type Sealer interface {
	Seal(plain string) (string, error)
	Unseal(sealed string) (string, error)
}

// KeyRing implements Sealer using AES-256-GCM in the exact wire format used by orgserver
// (sha256(key), base64(nonce || ciphertext)). It seals with Primary and unseals with Primary
// first, falling back to Legacy keys in order so existing orgs' tokens sealed under
// CONTEXT_DROP_TOKEN_KEY remain readable across cutover and can be re-sealed cleanly.
type KeyRing struct {
	primary []byte
	legacy  [][]byte
}

// NewKeyRing constructs a KeyRing from a required primary key and zero or more legacy keys.
func NewKeyRing(primary string, legacy ...string) (*KeyRing, error) {
	if strings.TrimSpace(primary) == "" {
		return nil, errors.New("no Slack token key is configured (CONTEXT_DROP_SLACK_TOKEN_KEY)")
	}
	pSum := sha256.Sum256([]byte(primary))
	kr := &KeyRing{primary: pSum[:]}
	for _, k := range legacy {
		if k == "" || k == primary {
			continue
		}
		lSum := sha256.Sum256([]byte(k))
		dup := false
		for _, prev := range kr.legacy {
			if string(prev) == string(lSum[:]) {
				dup = true
				break
			}
		}
		if !dup {
			kr.legacy = append(kr.legacy, lSum[:])
		}
	}
	return kr, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealWith(key []byte, plain string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func unsealWith(key []byte, sealed string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed token is too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("cannot unseal a stored token; was the token key changed?")
	}
	return string(plain), nil
}

// Seal encrypts plain using the primary key.
func (k *KeyRing) Seal(plain string) (string, error) {
	if k == nil || len(k.primary) == 0 {
		return "", errors.New("no token key is configured")
	}
	return sealWith(k.primary, plain)
}

// Unseal decrypts sealed using the primary key first, then any configured legacy keys.
func (k *KeyRing) Unseal(sealed string) (string, error) {
	if k == nil || len(k.primary) == 0 {
		return "", errors.New("no token key is configured")
	}
	if plain, err := unsealWith(k.primary, sealed); err == nil {
		return plain, nil
	}
	for _, lk := range k.legacy {
		if plain, err := unsealWith(lk, sealed); err == nil {
			return plain, nil
		}
	}
	return "", errors.New("cannot unseal a stored token; was the token key changed?")
}

// UnsealPrimary decrypts sealed using ONLY the primary key.
func (k *KeyRing) UnsealPrimary(sealed string) (string, error) {
	if k == nil || len(k.primary) == 0 {
		return "", errors.New("no token key is configured")
	}
	return unsealWith(k.primary, sealed)
}

// LegacySealer returns a Sealer backed by the first configured legacy key (for re-sealing
// secrets back to core's old CONTEXT_DROP_TOKEN_KEY during a rollback), or nil if no legacy
// key is configured.
func (k *KeyRing) LegacySealer() Sealer {
	if k == nil || len(k.legacy) == 0 {
		return nil
	}
	return &KeyRing{primary: k.legacy[0]}
}

// Reseal re-encrypts sealed under the primary key if it was encrypted under a legacy key,
// verifying the re-sealed ciphertext round-trips to the exact original plaintext.
// Returns (ciphertext, changed, err).
func (k *KeyRing) Reseal(sealed string) (string, bool, error) {
	if sealed == "" {
		return "", false, nil
	}
	if _, err := k.UnsealPrimary(sealed); err == nil {
		return sealed, false, nil
	}
	plain, err := k.Unseal(sealed)
	if err != nil {
		return "", false, err
	}
	fresh, err := k.Seal(plain)
	if err != nil {
		return "", false, err
	}
	check, err := k.UnsealPrimary(fresh)
	if err != nil || check != plain {
		return "", false, errors.New("re-sealed token verification failed")
	}
	return fresh, true, nil
}

// VerifyAndResealState checks every sealed secret inside a Slack org state.
// When reseal is true and sealer is a *KeyRing, secrets sealed under a legacy key are re-sealed
// under the primary key and verified. When reseal is false, every secret is verified readable.
func VerifyAndResealState(st *state, sealer Sealer, reseal bool) (verified, resealed int, err error) {
	if st == nil {
		return 0, 0, nil
	}
	if sealer == nil {
		return 0, 0, errors.New("no sealer configured")
	}
	kr, _ := sealer.(*KeyRing)
	check := func(field string, ptr *string) error {
		if ptr == nil || *ptr == "" {
			return nil
		}
		if reseal && kr != nil {
			fresh, changed, rerr := kr.Reseal(*ptr)
			if rerr != nil {
				return fmt.Errorf("%s: %w", field, rerr)
			}
			*ptr = fresh
			verified++
			if changed {
				resealed++
			}
			return nil
		}
		if _, uerr := sealer.Unseal(*ptr); uerr != nil {
			return fmt.Errorf("%s: %w", field, uerr)
		}
		verified++
		return nil
	}
	if st.App != nil {
		if err := check("app.client_secret", &st.App.ClientSecretSealed); err != nil {
			return verified, resealed, err
		}
		if err := check("app.signing_secret", &st.App.SigningSecretSealed); err != nil {
			return verified, resealed, err
		}
	}
	for i := range st.Installs {
		if err := check(fmt.Sprintf("installs[%d].token", i), &st.Installs[i].TokenSealed); err != nil {
			return verified, resealed, err
		}
		if err := check(fmt.Sprintf("installs[%d].signing_secret", i), &st.Installs[i].SigningSealed); err != nil {
			return verified, resealed, err
		}
	}
	if st.BotConfig != nil {
		if err := check("bot_config.token", &st.BotConfig.TokenSealed); err != nil {
			return verified, resealed, err
		}
		if err := check("bot_config.refresh", &st.BotConfig.RefreshSealed); err != nil {
			return verified, resealed, err
		}
	}
	for i := range st.Bots {
		if err := check(fmt.Sprintf("bots[%d].client_secret", i), &st.Bots[i].ClientSecretSealed); err != nil {
			return verified, resealed, err
		}
		if err := check(fmt.Sprintf("bots[%d].signing_secret", i), &st.Bots[i].SigningSecretSealed); err != nil {
			return verified, resealed, err
		}
		if err := check(fmt.Sprintf("bots[%d].token", i), &st.Bots[i].TokenSealed); err != nil {
			return verified, resealed, err
		}
	}
	return verified, resealed, nil
}

// sealState seals fields and an expiry using Sealer (compatible with extensions.SealState).
func sealState(s Sealer, exp time.Time, fields ...string) (string, error) {
	return s.Seal(strings.Join(append(fields, strconv.FormatInt(exp.Unix(), 10)), "\n"))
}

// openState opens a state sealed by sealState or extensions.SealState.
func openState(s Sealer, state string, n int) ([]string, bool) {
	raw, err := s.Unseal(state)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(raw, "\n")
	if len(parts) != n+1 {
		return nil, false
	}
	exp, err := strconv.ParseInt(parts[n], 10, 64)
	if err != nil || time.Now().After(time.Unix(exp, 0)) {
		return nil, false
	}
	return parts[:n], true
}

// oauthStateV2Prefix tags OAuth state parameters minted by the standalone/migrated Slack extension
// with an outer org routing hint ("v2:<org>:<sealed>"). The org is ALSO inside the authenticated
// ciphertext and cross-checked on open, so tampering with the prefix is rejected.
const oauthStateV2Prefix = "v2:"

// parseOAuthStateHint extracts the org routing hint from a v2 OAuth state parameter, if present.
func parseOAuthStateHint(state string) (org, inner string, isV2 bool) {
	rest, ok := strings.CutPrefix(state, oauthStateV2Prefix)
	if !ok {
		return "", state, false
	}
	org, inner, ok = strings.Cut(rest, ":")
	if !ok || org == "" || inner == "" {
		return "", state, false
	}
	return org, inner, true
}
