package jws

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	json "encoding/json/v2"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
)

func pemOf(t *testing.T, typ string, der []byte) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func pkcs8(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf(t, "PRIVATE KEY", der)
}

func split(t *testing.T, token string) (header, claims map[string]any, input string, sig []byte) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	dec := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := json.Unmarshal(dec(parts[0]), &header); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(dec(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return header, claims, parts[0] + "." + parts[1], dec(parts[2])
}

func TestSignES256(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	parsed, err := ParseECKey(pkcs8(t, key))
	if err != nil {
		t.Fatal(err)
	}
	token, err := Sign(parsed, map[string]string{"alg": "ES256", "kid": "KEY"}, map[string]any{"iss": "TEAM", "iat": 1})
	if err != nil {
		t.Fatal(err)
	}
	header, claims, input, sig := split(t, token)
	if header["alg"] != "ES256" || header["kid"] != "KEY" || claims["iss"] != "TEAM" {
		t.Errorf("header %v claims %v", header, claims)
	}
	if len(sig) != 64 {
		t.Fatalf("signature is %d bytes, want r||s of 64", len(sig))
	}
	digest := sha256.Sum256([]byte(input))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		t.Error("signature does not verify")
	}
}

func TestSignRS256(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	parsed, err := ParseRSAKey(pkcs8(t, key))
	if err != nil {
		t.Fatal(err)
	}
	token, err := Sign(parsed, map[string]string{"alg": "RS256"}, map[string]string{"iss": "sa"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, input, sig := split(t, token)
	digest := sha256.Sum256([]byte(input))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Error(err)
	}
}

func TestSignErrors(t *testing.T) {
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := Sign(edKey, map[string]string{}, map[string]string{}); err == nil {
		t.Error("an Ed25519 key was accepted")
	}
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if _, err := Sign(ecKey, func() {}, map[string]string{}); err == nil {
		t.Error("an unmarshalable header was accepted")
	}
	if _, err := Sign(ecKey, map[string]string{}, func() {}); err == nil {
		t.Error("unmarshalable claims were accepted")
	}
	if _, err := rawSignature([]byte{1, 2, 3}); err == nil {
		t.Error("a malformed signature was accepted")
	}
	tiny := &rsa.PrivateKey{N: big.NewInt(15), E: 65537, D: big.NewInt(1)}
	if _, err := Sign(tiny, map[string]string{}, map[string]string{}); err == nil {
		t.Error("an invalid RSA key signed")
	}
}

// signer hides the concrete key type, as a KMS or HSM signer does.
type signer struct{ crypto.Signer }

func TestSignOpaqueSigner(t *testing.T) {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	token, err := Sign(signer{ecKey}, map[string]string{"alg": "ES256"}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, input, sig := split(t, token)
	digest := sha256.Sum256([]byte(input))
	if len(sig) != 64 || !ecdsa.Verify(&ecKey.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("ES256 signature does not verify")
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	if token, err = Sign(signer{rsaKey}, map[string]string{"alg": "RS256"}, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	_, _, input, sig = split(t, token)
	digest = sha256.Sum256([]byte(input))
	if err := rsa.VerifyPKCS1v15(&rsaKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Error(err)
	}
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if _, err := Sign(signer{p384}, map[string]string{}, map[string]string{}); err == nil {
		t.Error("a P-384 key was accepted")
	}
}

func TestParseKeyForms(t *testing.T) {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	sec1, _ := x509.MarshalECPrivateKey(ecKey)
	if _, err := ParseECKey(pemOf(t, "EC PRIVATE KEY", sec1)); err != nil {
		t.Errorf("SEC 1: %v", err)
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := ParseRSAKey(pemOf(t, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))); err != nil {
		t.Errorf("PKCS #1: %v", err)
	}
}

func TestParseKeyErrors(t *testing.T) {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	garbage := pemOf(t, "PRIVATE KEY", []byte("garbage"))
	for name, data := range map[string][]byte{
		"no PEM":  []byte("not a key"),
		"garbage": garbage,
		"P-384":   pkcs8(t, p384),
		"RSA":     pkcs8(t, rsaKey),
	} {
		if _, err := ParseECKey(data); err == nil {
			t.Errorf("ParseECKey accepted %s", name)
		}
	}
	for name, data := range map[string][]byte{
		"no PEM":  []byte("not a key"),
		"garbage": garbage,
		"EC":      pkcs8(t, ecKey),
	} {
		if _, err := ParseRSAKey(data); err == nil {
			t.Errorf("ParseRSAKey accepted %s", name)
		}
	}
}
