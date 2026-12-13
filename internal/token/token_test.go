package token

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newSigner(t *testing.T, now *time.Time) *Signer {
	t.Helper()
	s, err := New("k2", map[string][]byte{"k1": []byte("old-key-old-key-old-key-old-key!"), "k2": []byte("new-key-new-key-new-key-new-key!")},
		func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSigner(t, &now)
	tok, _ := s.Sign("u1", "t1", time.Minute)
	c, err := s.Verify(tok)
	if err != nil || c.User != "u1" || c.Title != "t1" {
		t.Fatalf("got %+v %v", c, err)
	}
}

func TestExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSigner(t, &now)
	tok, _ := s.Sign("u1", "t1", time.Minute)
	now = now.Add(time.Minute)
	if _, err := s.Verify(tok); !errors.Is(err, ErrExpired) {
		t.Fatalf("want expired, got %v", err)
	}
}

func TestTamper(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSigner(t, &now)
	tok, _ := s.Sign("u1", "t1", time.Minute)
	p := strings.Split(tok, ".")
	other, _ := s.Sign("u2", "t1", time.Minute)
	p[2] = strings.Split(other, ".")[2]
	if _, err := s.Verify(strings.Join(p, ".")); !errors.Is(err, ErrSignature) {
		t.Fatalf("want signature error, got %v", err)
	}
}

func TestMalformed(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newSigner(t, &now)
	for _, tok := range []string{"", "x", "v1.k2.a", "v2.k2.a.b", "v1.k2.!!.!!"} {
		if _, err := s.Verify(tok); err == nil {
			t.Fatalf("%q should fail", tok)
		}
	}
}

func TestRotationKeepsOldTokensValid(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	keys := map[string][]byte{"k1": []byte("old-key-old-key-old-key-old-key!")}
	oldS, _ := New("k1", keys, func() time.Time { return now })
	tok, _ := oldS.Sign("u1", "t1", time.Minute)
	keys["k2"] = []byte("new-key-new-key-new-key-new-key!")
	newS, _ := New("k2", keys, func() time.Time { return now })
	if _, err := newS.Verify(tok); err != nil {
		t.Fatalf("old token must still verify: %v", err)
	}
	fresh, _ := newS.Sign("u1", "t1", time.Minute)
	if !strings.HasPrefix(fresh, "v1.k2.") {
		t.Fatal("new tokens must use the current key")
	}
}

func BenchmarkSign(b *testing.B) {
	now := time.Now()
	s, _ := New("k", map[string][]byte{"k": []byte("0123456789abcdef0123456789abcdef")}, func() time.Time { return now })
	for i := 0; i < b.N; i++ {
		s.Sign("user-1", "title-1", time.Minute)
	}
}

func BenchmarkVerify(b *testing.B) {
	now := time.Now()
	s, _ := New("k", map[string][]byte{"k": []byte("0123456789abcdef0123456789abcdef")}, func() time.Time { return now })
	tok, _ := s.Sign("user-1", "title-1", time.Minute)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = s.Verify(tok)
	}
}
