// Package token signs and verifies short-lived playback tokens.
//
// Format: v1.<kid>.<base64url(json claims)>.<base64url(hmac-sha256)>
// The kid selects a signing key, so keys can rotate without invalidating
// tokens that are still inside their TTL.
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	ErrMalformed  = errors.New("token: malformed")
	ErrUnknownKey = errors.New("token: unknown key id")
	ErrSignature  = errors.New("token: bad signature")
	ErrExpired    = errors.New("token: expired")
)

type Claims struct {
	User  string `json:"u"`
	Title string `json:"t"`
	Exp   int64  `json:"exp"`
}

type Signer struct {
	current string
	keys    map[string][]byte
	now     func() time.Time
}

// New returns a Signer. current is the kid used for signing; every key in keys
// is accepted for verification.
func New(current string, keys map[string][]byte, now func() time.Time) (*Signer, error) {
	if _, ok := keys[current]; !ok {
		return nil, ErrUnknownKey
	}
	if now == nil {
		now = time.Now
	}
	return &Signer{current: current, keys: keys, now: now}, nil
}

var enc = base64.RawURLEncoding

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func (s *Signer) Sign(user, title string, ttl time.Duration) (string, Claims) {
	c := Claims{User: user, Title: title, Exp: s.now().Add(ttl).Unix()}
	body, _ := json.Marshal(c)
	signed := "v1." + s.current + "." + enc.EncodeToString(body)
	return signed + "." + enc.EncodeToString(mac(s.keys[s.current], signed)), c
}

func (s *Signer) Verify(tok string) (Claims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return Claims{}, ErrMalformed
	}
	key, ok := s.keys[parts[1]]
	if !ok {
		return Claims{}, ErrUnknownKey
	}
	sig, err := enc.DecodeString(parts[3])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	if !hmac.Equal(sig, mac(key, strings.Join(parts[:3], "."))) {
		return Claims{}, ErrSignature
	}
	raw, err := enc.DecodeString(parts[2])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return Claims{}, ErrMalformed
	}
	if s.now().Unix() >= c.Exp {
		return c, ErrExpired
	}
	return c, nil
}
