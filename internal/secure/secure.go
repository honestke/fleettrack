// Package secure has the cryptography FleetTrack relies on: encrypting device
// secrets at rest, signing and verifying device messages, and API tokens.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Sealer encrypts small secrets with AES-256-GCM. Each ciphertext records the
// key id it was sealed with, so keys can be rotated: add the new key, make it
// current, and old ciphertexts still open with the old key.
type Sealer struct {
	current string
	aeads   map[string]cipher.AEAD
}

// NewSealer takes keys as id → 32 raw bytes, and the id to seal new data with.
func NewSealer(keys map[string][]byte, current string) (*Sealer, error) {
	s := &Sealer{current: current, aeads: map[string]cipher.AEAD{}}
	for id, key := range keys {
		if len(key) != 32 {
			return nil, fmt.Errorf("key %q must be 32 bytes, got %d", id, len(key))
		}
		if strings.Contains(id, ".") || id == "" {
			return nil, fmt.Errorf("key id %q must be non-empty and contain no dots", id)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		s.aeads[id] = aead
	}
	if _, ok := s.aeads[current]; !ok {
		return nil, fmt.Errorf("current key %q is not among the keys", current)
	}
	return s, nil
}

// ParseKeys reads "id1:base64key1,id2:base64key2".
func ParseKeys(spec string) (map[string][]byte, error) {
	keys := map[string][]byte{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, b64, ok := strings.Cut(part, ":")
		if !ok {
			return nil, errors.New("keys must look like id:base64key")
		}
		key, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("key %q is not valid base64: %w", id, err)
		}
		keys[id] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("no keys given")
	}
	return keys, nil
}

// Seal encrypts plaintext, binding it to context (for example the device id)
// so a ciphertext cannot be copied onto another record.
func (s *Sealer) Seal(plaintext, context []byte) (string, error) {
	aead := s.aeads[s.current]
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := aead.Seal(nonce, nonce, plaintext, context)
	return s.current + "." + base64.RawStdEncoding.EncodeToString(ct), nil
}

var ErrOpen = errors.New("cannot decrypt secret")

func (s *Sealer) Open(sealed string, context []byte) ([]byte, error) {
	id, b64, ok := strings.Cut(sealed, ".")
	aead, known := s.aeads[id]
	if !ok || !known {
		return nil, ErrOpen
	}
	raw, err := base64.RawStdEncoding.DecodeString(b64)
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, ErrOpen
	}
	pt, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], context)
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}

// RandomToken returns n random bytes, URL-safe base64 encoded.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the OS random source failing is unrecoverable
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// HashToken is for high-entropy tokens only, never passwords.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// --- Device message signatures -------------------------------------------

// MaxClockSkew is how far a device's clock may drift before its messages are
// refused. It also bounds how long a nonce must be remembered.
const MaxClockSkew = 5 * time.Minute

// SigningString is what a device signs for an HTTP request:
// device id, unix seconds, nonce and the hex SHA-256 of the body, one per line.
func SigningString(deviceID string, unix int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return deviceID + "\n" + strconv.FormatInt(unix, 10) + "\n" + nonce + "\n" + hex.EncodeToString(sum[:])
}

// Sign returns the hex HMAC-SHA256 of msg.
func Sign(secret []byte, msg string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// VerifySignature compares in constant time.
func VerifySignature(secret []byte, msg, signature string) bool {
	want, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(msg))
	return hmac.Equal(m.Sum(nil), want)
}

// FreshTimestamp reports whether a device timestamp is within the allowed skew.
func FreshTimestamp(unix int64, now time.Time) bool {
	d := now.Sub(time.Unix(unix, 0))
	return d <= MaxClockSkew && d >= -MaxClockSkew
}

// MQTTPassword is what a device sends as its MQTT password: "<unix>.<hmac>"
// over "mqtt\n<device id>\n<unix>". It expires with MaxClockSkew, so a
// captured password is useless minutes later.
func MQTTPassword(secret []byte, deviceID string, unix int64) string {
	ts := strconv.FormatInt(unix, 10)
	return ts + "." + Sign(secret, "mqtt\n"+deviceID+"\n"+ts)
}

func VerifyMQTTPassword(secret []byte, deviceID, password string, now time.Time) bool {
	ts, sig, ok := strings.Cut(password, ".")
	if !ok {
		return false
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || !FreshTimestamp(unix, now) {
		return false
	}
	return VerifySignature(secret, "mqtt\n"+deviceID+"\n"+ts, sig)
}
