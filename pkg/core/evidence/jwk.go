package evidence

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

type PublicJWK struct {
	Kty    string   `json:"kty"`
	Crv    string   `json:"crv"`
	X      string   `json:"x"`
	Kid    string   `json:"kid,omitempty"`
	Use    string   `json:"use,omitempty"`
	Alg    string   `json:"alg,omitempty"`
	KeyOps []string `json:"key_ops,omitempty"`
}

type PrivateJWK struct {
	PublicJWK
	D string `json:"d"`
}

type jwkSet struct {
	Keys []PublicJWK `json:"keys"`
}

func JWKThumbprint(pub ed25519.PublicKey) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", fmt.Errorf("%w: expected %d-byte Ed25519 public key", ErrInvalidKey, ed25519.PublicKeySize)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf(`{"crv":"Ed25519","kty":"OKP","x":%q}`, base64.RawURLEncoding.EncodeToString(pub))))
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func MarshalPublicJWK(pub ed25519.PublicKey) ([]byte, error) {
	kid, err := JWKThumbprint(pub)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(PublicJWK{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(pub), Kid: kid, Use: "sig", Alg: "EdDSA"}, "", "  ")
}

func MarshalPrivateJWK(priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: expected %d-byte Ed25519 private key", ErrInvalidKey, ed25519.PrivateKeySize)
	}
	pub := priv.Public().(ed25519.PublicKey)
	kid, err := JWKThumbprint(pub)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(PrivateJWK{
		PublicJWK: PublicJWK{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(pub), Kid: kid, Use: "sig", Alg: "EdDSA"},
		D:         base64.RawURLEncoding.EncodeToString(priv.Seed()),
	}, "", "  ")
}

func ParsePublicKeys(raw []byte) ([]PublicKey, error) {
	trimmed := bytes.TrimSpace(raw)
	var probe map[string]json.RawMessage
	if err := strictDecodeJSON(trimmed, &probe); err != nil {
		return nil, fmt.Errorf("%w: decode JWK JSON: %w", ErrInvalidKey, err)
	}
	if _, hasKeys := probe["keys"]; hasKeys {
		var set jwkSet
		if err := strictDecodeJSON(trimmed, &set); err != nil || len(set.Keys) == 0 {
			return nil, fmt.Errorf("%w: invalid or empty JWK set", ErrInvalidKey)
		}
		out, seen := make([]PublicKey, 0, len(set.Keys)), make(map[string]struct{}, len(set.Keys))
		for _, item := range set.Keys {
			pk, err := publicKeyFromJWK(item)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[pk.KeyID]; dup {
				return nil, fmt.Errorf("%w: duplicate kid %q", ErrInvalidKey, pk.KeyID)
			}
			seen[pk.KeyID] = struct{}{}
			out = append(out, pk)
		}
		return out, nil
	}
	var jwk PublicJWK
	if err := strictDecodeJSON(trimmed, &jwk); err != nil {
		return nil, fmt.Errorf("%w: decode public JWK: %w", ErrInvalidKey, err)
	}
	pk, err := publicKeyFromJWK(jwk)
	if err != nil {
		return nil, err
	}
	return []PublicKey{pk}, nil
}

func publicKeyFromJWK(jwk PublicJWK) (PublicKey, error) {
	if jwk.Kty != "OKP" || jwk.Crv != "Ed25519" || (jwk.Use != "" && jwk.Use != "sig") || (jwk.Alg != "" && jwk.Alg != "EdDSA") {
		return PublicKey{}, fmt.Errorf("%w: unsupported JWK parameters", ErrInvalidKey)
	}
	pubBytes, err := decodeRawURLBytes(jwk.X, ed25519.PublicKeySize, "x")
	if err != nil {
		return PublicKey{}, err
	}
	pub := ed25519.PublicKey(pubBytes)
	kid, err := JWKThumbprint(pub)
	if err != nil || (jwk.Kid != "" && jwk.Kid != kid) {
		return PublicKey{}, fmt.Errorf("%w: JWK kid mismatch", ErrInvalidKey)
	}
	return PublicKey{KeyID: kid, Key: pub}, nil
}

func ParsePrivateKey(raw []byte) (ed25519.PrivateKey, string, error) {
	var jwk PrivateJWK
	if err := strictDecodeJSON(bytes.TrimSpace(raw), &jwk); err != nil {
		return nil, "", fmt.Errorf("%w: decode private JWK: %w", ErrInvalidKey, err)
	}
	pk, err := publicKeyFromJWK(jwk.PublicJWK)
	if err != nil {
		return nil, "", err
	}
	seed, err := decodeRawURLBytes(jwk.D, ed25519.SeedSize, "d")
	if err != nil {
		return nil, "", err
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if subtle.ConstantTimeCompare(priv.Public().(ed25519.PublicKey), pk.Key) != 1 {
		return nil, "", fmt.Errorf("%w: private JWK x does not match seed d", ErrInvalidKey)
	}
	return priv, pk.KeyID, nil
}

func decodeRawURLBytes(encoded string, wantLen int, field string) ([]byte, error) {
	if strings.TrimSpace(encoded) == "" {
		return nil, fmt.Errorf("%w: missing JWK %s", ErrInvalidKey, field)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) != wantLen {
		return nil, fmt.Errorf("%w: invalid JWK %s", ErrInvalidKey, field)
	}
	return decoded, nil
}
