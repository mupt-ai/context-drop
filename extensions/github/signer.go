package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"time"
)

// Signer loads an operator-provided GitHub App key once. Neither the key
// nor a generated app token is written to the organization database.
func Signer(issuer string, data []byte) (AppJWT, error) {
	block, _ := pem.Decode(data)
	invalid := errors.New("invalid GitHub App configuration")
	if issuer == "" || block == nil {
		return nil, invalid
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, invalid
		}
		key, _ = k.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 {
		return nil, invalid
	}
	encode := base64.RawURLEncoding.EncodeToString
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		now := time.Now().Unix()
		claims, err := json.Marshal(map[string]any{"iss": issuer, "iat": now - 60, "exp": now + 480})
		if err != nil {
			return "", err
		}
		message := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
		digest := sha256.Sum256([]byte(message))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			return "", err
		}
		return message + "." + encode(sig), nil
	}, nil
}
