package secure

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func testSealer(t *testing.T) *Sealer {
	t.Helper()
	s, err := NewSealer(map[string][]byte{
		"k1": bytes.Repeat([]byte{1}, 32),
		"k2": bytes.Repeat([]byte{2}, 32),
	}, "k2")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSealRoundTrip(t *testing.T) {
	s := testSealer(t)
	sealed, err := s.Seal([]byte("device-secret"), []byte("dev-1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "k2.") {
		t.Fatalf("expected current key id prefix, got %q", sealed)
	}
	if strings.Contains(sealed, "device-secret") {
		t.Fatal("plaintext visible in ciphertext")
	}
	got, err := s.Open(sealed, []byte("dev-1"))
	if err != nil || string(got) != "device-secret" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestSealIsBoundToContext(t *testing.T) {
	s := testSealer(t)
	sealed, _ := s.Seal([]byte("secret"), []byte("dev-1"))
	if _, err := s.Open(sealed, []byte("dev-2")); err == nil {
		t.Fatal("a secret sealed for dev-1 must not open for dev-2")
	}
}

func TestSealDetectsTampering(t *testing.T) {
	s := testSealer(t)
	sealed, _ := s.Seal([]byte("secret"), nil)
	flipped := []byte(sealed)
	flipped[len(flipped)-2] ^= 1
	if _, err := s.Open(string(flipped), nil); err == nil {
		t.Fatal("tampered ciphertext must not open")
	}
	if _, err := s.Open("k9."+strings.SplitN(sealed, ".", 2)[1], nil); err == nil {
		t.Fatal("unknown key id must not open")
	}
}

func TestKeyRotation(t *testing.T) {
	old, _ := NewSealer(map[string][]byte{"k1": bytes.Repeat([]byte{1}, 32)}, "k1")
	sealed, _ := old.Seal([]byte("secret"), nil)
	rotated := testSealer(t) // knows k1 and k2, seals with k2
	got, err := rotated.Open(sealed, nil)
	if err != nil || string(got) != "secret" {
		t.Fatalf("old ciphertext should still open after rotation: %v", err)
	}
}

func TestNewSealerRejectsBadKeys(t *testing.T) {
	if _, err := NewSealer(map[string][]byte{"k": []byte("short")}, "k"); err == nil {
		t.Error("short key accepted")
	}
	if _, err := NewSealer(map[string][]byte{"k": bytes.Repeat([]byte{1}, 32)}, "other"); err == nil {
		t.Error("missing current key accepted")
	}
}

func TestParseKeys(t *testing.T) {
	keys, err := ParseKeys("a:" + strings.Repeat("A", 43) + "=, b:" + strings.Repeat("B", 43) + "=")
	if err != nil || len(keys["a"]) != 32 || len(keys["b"]) != 32 {
		t.Fatalf("ParseKeys = %v, %v", keys, err)
	}
	if _, err := ParseKeys("nonsense"); err == nil {
		t.Error("malformed spec accepted")
	}
}

func TestSignatures(t *testing.T) {
	secret := []byte("s3cret")
	msg := SigningString("dev-1", 1_800_000_000, "nonce-123", []byte(`{"points":[]}`))
	sig := Sign(secret, msg)
	if !VerifySignature(secret, msg, sig) {
		t.Fatal("valid signature rejected")
	}
	if VerifySignature([]byte("other"), msg, sig) {
		t.Fatal("signature with the wrong secret accepted")
	}
	tampered := SigningString("dev-1", 1_800_000_000, "nonce-123", []byte(`{"points":[1]}`))
	if VerifySignature(secret, tampered, sig) {
		t.Fatal("signature accepted for a different body")
	}
	if VerifySignature(secret, msg, "zz") {
		t.Fatal("non-hex signature accepted")
	}
}

func TestFreshTimestamp(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if !FreshTimestamp(now.Unix()-60, now) || !FreshTimestamp(now.Unix()+60, now) {
		t.Error("a minute of skew should be accepted")
	}
	if FreshTimestamp(now.Add(-6*time.Minute).Unix(), now) || FreshTimestamp(now.Add(6*time.Minute).Unix(), now) {
		t.Error("six minutes of skew should be refused")
	}
}

func TestMQTTPassword(t *testing.T) {
	secret := []byte("s3cret")
	now := time.Unix(1_800_000_000, 0)
	pw := MQTTPassword(secret, "dev-1", now.Unix())
	if !VerifyMQTTPassword(secret, "dev-1", pw, now) {
		t.Fatal("fresh password rejected")
	}
	if VerifyMQTTPassword(secret, "dev-2", pw, now) {
		t.Fatal("password accepted for another device")
	}
	if VerifyMQTTPassword(secret, "dev-1", pw, now.Add(10*time.Minute)) {
		t.Fatal("expired password accepted")
	}
	if VerifyMQTTPassword(secret, "dev-1", "garbage", now) {
		t.Fatal("garbage accepted")
	}
}

func TestRandomTokenAndHash(t *testing.T) {
	a, b := RandomToken(32), RandomToken(32)
	if a == b || len(a) < 40 {
		t.Fatalf("tokens look wrong: %q %q", a, b)
	}
	if HashToken(a) == HashToken(b) || len(HashToken(a)) != 64 {
		t.Fatal("hash looks wrong")
	}
}
