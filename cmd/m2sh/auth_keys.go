package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"time"
)

type publicJWK struct {
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func newSigningPair() (string, string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	private := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	enc := base64.RawURLEncoding.EncodeToString
	public := publicJWK{"RSA", "RS256", "sig", enc(key.N.Bytes()), enc(big.NewInt(int64(key.E)).Bytes())}
	jwks, err := json.Marshal(map[string][]publicJWK{"keys": {public}})
	return strings.TrimSpace(string(private)), string(jwks), err
}

func matchesJWKS(key *rsa.PublicKey, raw string) bool {
	var set struct{ Keys []publicJWK }
	if json.Unmarshal([]byte(raw), &set) != nil {
		return false
	}
	enc := base64.RawURLEncoding.EncodeToString
	for _, k := range set.Keys {
		if k.Kty == "RSA" && (k.Alg == "" || k.Alg == "RS256") && (k.Use == "" || k.Use == "sig") &&
			k.N == enc(key.N.Bytes()) && k.E == enc(big.NewInt(int64(key.E)).Bytes()) {
			return true
		}
	}
	return false
}

func signingPublic(private, jwks string) (*rsa.PublicKey, error) {
	invalid := errors.New("JWT_PRIVATE_KEY and JWKS missing, invalid or mismatched; refusing to rotate")
	// Convex Auth installations may flatten PEM newlines into spaces.
	body, ok := strings.CutPrefix(strings.TrimSpace(private), "-----BEGIN PRIVATE KEY-----")
	body, end := strings.CutSuffix(body, "-----END PRIVATE KEY-----")
	if !ok || !end {
		return nil, invalid
	}
	der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	if err != nil {
		return nil, invalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, invalid
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok || key.N.BitLen() < 2048 || !matchesJWKS(&key.PublicKey, jwks) {
		return nil, invalid
	}
	return &key.PublicKey, nil
}

// Check evidence of a signed Convex Auth session, not which provider issued
// the upstream identity or whether the session has since been revoked.
func validSession(token, site string, key *rsa.PublicKey) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	decode := base64.RawURLEncoding.DecodeString
	header, hErr := decode(parts[0])
	sig, sErr := decode(parts[2])
	var h struct{ Alg string }
	if hErr != nil || sErr != nil || json.Unmarshal(header, &h) != nil || h.Alg != "RS256" {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return false
	}
	payload, err := decode(parts[1])
	var claims struct {
		Iss, Sub, Aud string
		Exp, Iat, Nbf int64
	}
	now := time.Now().Unix()
	return err == nil && json.Unmarshal(payload, &claims) == nil && claims.Iss == site &&
		claims.Aud == "convex" && claims.Sub != "" && claims.Exp > now &&
		claims.Iat > 0 && claims.Iat <= now && claims.Nbf <= now
}
