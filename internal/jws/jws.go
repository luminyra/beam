// Package jws signs the compact JSON Web Tokens that the push services
// accept as credentials: ES256 for APNs provider tokens and RS256 for
// Google service account assertions (RFC 7515, RFC 7518).
package jws

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	json "encoding/json/v2"
	"encoding/pem"
	"errors"
	"math/big"
)

// Sign returns header.claims.signature, with the header and claims
// marshaled as JSON. The key's public key must be an ECDSA key on P-256 for
// ES256 or an RSA key for RS256; header must name the matching alg. The key
// may be any crypto.Signer, such as one backed by a KMS or an HSM, that
// signs a SHA-256 digest: ASN.1 DER for ECDSA, PKCS #1 v1.5 for RSA.
func Sign(key crypto.Signer, header, claims any) (string, error) {
	var ec bool
	switch pub := key.Public().(type) {
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() {
			return "", errors.New("jws: the ECDSA key is not on P-256")
		}
		ec = true
	case *rsa.PublicKey:
	default:
		return "", errors.New("jws: unsupported key type")
	}
	h, err := json.Marshal(header, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	input := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	digest := sha256.Sum256([]byte(input))
	sig, err := key.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return "", err
	}
	if ec {
		if sig, err = rawSignature(sig); err != nil {
			return "", err
		}
	}
	return input + "." + enc.EncodeToString(sig), nil
}

// rawSignature converts an ASN.1 ECDSA signature to the 64-byte r||s form
// that JWS ES256 requires (RFC 7518, section 3.4).
func rawSignature(der []byte) ([]byte, error) {
	var rs struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(der, &rs); err != nil || len(rest) != 0 {
		return nil, errors.New("jws: malformed ECDSA signature")
	}
	sig := make([]byte, 64)
	rs.R.FillBytes(sig[:32])
	rs.S.FillBytes(sig[32:])
	return sig, nil
}

// ParseECKey parses a PEM-encoded P-256 private key in PKCS #8 form, as in
// an APNs .p8 file, or in SEC 1 form.
func ParseECKey(data []byte) (*ecdsa.PrivateKey, error) {
	der, err := pemBytes(data)
	if err != nil {
		return nil, err
	}
	var key any
	if key, err = x509.ParsePKCS8PrivateKey(der); err != nil {
		if key, err = x509.ParseECPrivateKey(der); err != nil {
			return nil, errors.New("jws: the key is neither PKCS #8 nor SEC 1")
		}
	}
	ec, ok := key.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("jws: the key is not a P-256 ECDSA key")
	}
	return ec, nil
}

// ParseRSAKey parses a PEM-encoded RSA private key in PKCS #8 form, as in
// a Google service account file, or in PKCS #1 form.
func ParseRSAKey(data []byte) (*rsa.PrivateKey, error) {
	der, err := pemBytes(data)
	if err != nil {
		return nil, err
	}
	var key any
	if key, err = x509.ParsePKCS8PrivateKey(der); err != nil {
		if key, err = x509.ParsePKCS1PrivateKey(der); err != nil {
			return nil, errors.New("jws: the key is neither PKCS #8 nor PKCS #1")
		}
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("jws: the key is not an RSA key")
	}
	return rsaKey, nil
}

func pemBytes(data []byte) ([]byte, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("jws: no PEM block found")
	}
	return block.Bytes, nil
}
