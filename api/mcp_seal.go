package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// mcpSealer seals small JSON payloads so the MCP OAuth layer can stay
// stateless: registered client ids, wrapped authorization codes, upload
// tickets and the upstream state are all sealed values, not database rows.
//
// A sealed value is base64url(nonce || AES-256-GCM ciphertext). The purpose
// label is bound in as additional data, so a value sealed for one use (say,
// a client id) can't be replayed as another (say, an authorization code).
// Sealed values are encrypted, so clients can't read what's inside (the
// wrapped audius.co code, for one).
type mcpSealer struct {
	aead   cipher.AEAD
	macKey []byte
}

var errMcpSeal = errors.New("invalid or expired value")

func newMcpSealer(secret string) *mcpSealer {
	encKey := sha256.Sum256([]byte("audius-mcp-v1|enc|" + secret))
	macKey := sha256.Sum256([]byte("audius-mcp-v1|mac|" + secret))
	block, err := aes.NewCipher(encKey[:])
	if err != nil {
		panic(err) // 32-byte key; can't fail
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &mcpSealer{aead: aead, macKey: macKey[:]}
}

type mcpSealEnvelope struct {
	Exp int64           `json:"exp,omitempty"`
	V   json.RawMessage `json:"v"`
}

func (s *mcpSealer) mac(purpose string, body string) []byte {
	h := hmac.New(sha256.New, s.macKey)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(body))
	return h.Sum(nil)
}

// seal returns an encrypted value for v. A ttl of 0 means it never expires.
func (s *mcpSealer) seal(purpose string, v any, ttl time.Duration) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	env := mcpSealEnvelope{V: raw}
	if ttl != 0 {
		env.Exp = time.Now().Add(ttl).Unix()
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, envJSON, []byte("audius-mcp|"+purpose))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// open checks and decrypts a sealed value into v.
func (s *mcpSealer) open(purpose string, sealed string, v any) error {
	if sealed == "" || len(sealed) > 8192 {
		return errMcpSeal
	}
	data, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(data) < s.aead.NonceSize()+s.aead.Overhead() {
		return errMcpSeal
	}
	nonce, ct := data[:s.aead.NonceSize()], data[s.aead.NonceSize():]
	envJSON, err := s.aead.Open(nil, nonce, ct, []byte("audius-mcp|"+purpose))
	if err != nil {
		return errMcpSeal
	}
	var env mcpSealEnvelope
	if err := json.Unmarshal(envJSON, &env); err != nil {
		return errMcpSeal
	}
	if env.Exp != 0 && time.Now().Unix() > env.Exp {
		return errMcpSeal
	}
	if err := json.Unmarshal(env.V, v); err != nil {
		return errMcpSeal
	}
	return nil
}

// digest is a short, keyed fingerprint used to bind one sealed value to
// another (for example, a code to the client id it was issued for).
func (s *mcpSealer) digest(purpose string, value string) string {
	return base64.RawURLEncoding.EncodeToString(s.mac("digest|"+purpose, value)[:16])
}
