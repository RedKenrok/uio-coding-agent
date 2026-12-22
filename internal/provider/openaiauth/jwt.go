package openaiauth

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"
)

// ValidateID checks an OpenID Connect ID token and returns its subject and email. The signature must verify against one of the issuer's published RSA keys, and the issuer, audience, expiry, issue time and nonce must match what this sign-in expects. Every failure returns the same error, so a caller cannot learn which check rejected a forged token.
func ValidateID(token, keys, issuer, client, nonce string) (string, string, error) {
	invalid := errors.New("ID token validation failed")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", invalid
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	if err != nil {
		return "", "", invalid
	}
	payload, err := decode(parts[1])
	if err != nil {
		return "", "", invalid
	}
	signature, err := decode(parts[2])
	if err != nil {
		return "", "", invalid
	}
	var tokenHeader struct {
		Alg string
		Kid string
	}
	var claims struct {
		Issuer   string          `json:"iss"`
		Audience json.RawMessage `json:"aud"`
		Subject  string          `json:"sub"`
		Email    string
		Nonce    string
		Expiry   int64 `json:"exp"`
		Issued   int64 `json:"iat"`
	}
	if json.Unmarshal(header, &tokenHeader) != nil || json.Unmarshal(payload, &claims) != nil || tokenHeader.Alg != "RS256" {
		return "", "", invalid
	}
	var keySet struct {
		Keys []struct {
			Kty string
			Kid string
			Alg string
			Use string
			N   string
			E   string
		}
	}
	if json.Unmarshal([]byte(keys), &keySet) != nil {
		return "", "", invalid
	}
	verified := false
	for _, key := range keySet.Keys {
		if key.Kid != tokenHeader.Kid || key.Kty != "RSA" || key.Alg != "" && key.Alg != "RS256" || key.Use != "" && key.Use != "sig" {
			continue
		}
		modulus, err := decode(key.N)
		if err != nil {
			continue
		}
		exponentBytes, err := decode(key.E)
		if err != nil || len(exponentBytes) > 4 {
			continue
		}
		exponent := 0
		for _, octet := range exponentBytes {
			exponent = exponent*256 + int(octet)
		}
		if exponent < 3 {
			continue
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if rsa.VerifyPKCS1v15(&rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: exponent}, crypto.SHA256, digest[:], signature) == nil {
			verified = true
			break
		}
	}
	var audiences []string
	var audience string
	if json.Unmarshal(claims.Audience, &audience) == nil {
		audiences = []string{audience}
	} else {
		if err := json.Unmarshal(claims.Audience, &audiences); err != nil {
			return "", "", invalid
		}
	}
	validAudience := false
	for _, candidate := range audiences {
		if candidate == client {
			validAudience = true
		}
	}
	if !verified || claims.Issuer != issuer || !validAudience || claims.Subject == "" || claims.Expiry <= time.Now().Unix() || claims.Issued > time.Now().Add(time.Minute).Unix() || nonce != "" && claims.Nonce != nonce {
		return "", "", invalid
	}
	return claims.Subject, claims.Email, nil
}
