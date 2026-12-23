package apikey

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
)

const keyTag = "rs"

func Generate(pepper string) (raw, prefix, hash string, err error) {
	prefixBytes := make([]byte, 6)
	secretBytes := make([]byte, 24)
	if _, err = rand.Read(prefixBytes); err != nil {
		return "", "", "", err
	}
	if _, err = rand.Read(secretBytes); err != nil {
		return "", "", "", err
	}
	prefix = hex.EncodeToString(prefixBytes)
	raw = keyTag + "_" + prefix + "_" + hex.EncodeToString(secretBytes)
	return raw, prefix, Hash(raw, pepper), nil
}

func ParsePrefix(raw string) (string, error) {
	parts := strings.Split(raw, "_")
	if len(parts) != 3 || parts[0] != keyTag || len(parts[1]) != 12 || len(parts[2]) != 48 {
		return "", errors.New("invalid api key format")
	}
	return parts[1], nil
}

func Hash(raw, pepper string) string {
	mac := hmac.New(sha256.New, []byte(pepper))
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

func Verify(storedHash, raw, pepper string) bool {
	computed := Hash(raw, pepper)
	return subtle.ConstantTimeCompare([]byte(storedHash), []byte(computed)) == 1
}
