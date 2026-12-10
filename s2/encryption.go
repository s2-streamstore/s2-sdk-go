package s2

import (
	"encoding/base64"
	"net/http"
	"runtime"
	"strings"
)

const (
	s2EncryptionKeyHeader = "s2-encryption-key"
	encryptionKeyRedacted = "EncryptionKey(<redacted>)"
	encryptionKeyInvalid  = "EncryptionKey(<invalid>)"
)

// Encryption key material for append and read operations on encrypted streams.
type EncryptionKey struct {
	material *encryptionKeyMaterial
}

// encryptionKeyMaterial is the base64 key. Its length is left to the server,
// since it depends on the stream's cipher (spec C4).
type encryptionKeyMaterial struct {
	encoded []byte
}

var (
	newEncryptionKeyOp          = opScope{operation: "new_encryption_key", readOnly: true}
	newEncryptionKeyFromBytesOp = opScope{operation: "new_encryption_key_from_bytes", readOnly: true}
)

// Create a new [EncryptionKey] from base64-encoded key material. Whitespace
// around key is ignored. It fails with a [ValidationError] if key is empty or
// is not valid standard base64 with padding; the server checks the length.
func NewEncryptionKey(key string) (EncryptionKey, error) {
	normalized := strings.TrimSpace(key)
	if normalized == "" {
		return EncryptionKey{}, newEncryptionKeyOp.fail(errEmptyEncryptionKey(), 0)
	}
	// base64.StdEncoding.Decode silently skips CR and LF, which are invalid
	// inside an HTTP header value.
	if strings.ContainsAny(normalized, "\r\n") {
		return EncryptionKey{}, newEncryptionKeyOp.fail(newValidationError("invalid encryption key: not valid base64"), 0)
	}
	// Only the encoding is checked; the required key length depends on the
	// stream's cipher, so the server validates it.
	strict := base64.StdEncoding.Strict()
	decoded := make([]byte, strict.DecodedLen(len(normalized)))
	n, err := strict.Decode(decoded, []byte(normalized))
	clear(decoded)
	if err != nil || n == 0 {
		return EncryptionKey{}, newEncryptionKeyOp.fail(newValidationError("invalid encryption key: not valid base64"), 0)
	}

	material := newEncryptionKeyMaterial(len(normalized))
	copy(material.encoded, normalized)

	return EncryptionKey{material: material}, nil
}

// Create a new [EncryptionKey] from raw key material. An empty key fails with
// a [ValidationError]; the server checks the length.
func NewEncryptionKeyFromBytes(key []byte) (EncryptionKey, error) {
	if len(key) == 0 {
		return EncryptionKey{}, newEncryptionKeyFromBytesOp.fail(errEmptyEncryptionKey(), 0)
	}

	material := newEncryptionKeyMaterial(base64.StdEncoding.EncodedLen(len(key)))
	base64.StdEncoding.Encode(material.encoded, key)

	return EncryptionKey{material: material}, nil
}

func newEncryptionKeyMaterial(length int) *encryptionKeyMaterial {
	material := &encryptionKeyMaterial{encoded: make([]byte, length)}
	runtime.SetFinalizer(material, func(material *encryptionKeyMaterial) {
		clear(material.encoded)
	})
	return material
}

func (k EncryptionKey) String() string {
	if k.isZero() {
		return encryptionKeyInvalid
	}

	return encryptionKeyRedacted
}

func (k EncryptionKey) GoString() string {
	return k.String()
}

func (k EncryptionKey) headerValue() string {
	if k.material == nil {
		return ""
	}

	return string(k.material.encoded)
}

func (k EncryptionKey) isZero() bool {
	return k.material == nil || len(k.material.encoded) == 0
}

func errEmptyEncryptionKey() error {
	return newValidationError("invalid encryption key: empty")
}

func setEncryptionKeyHeader(headers http.Header, key *EncryptionKey) {
	if key == nil || key.isZero() {
		return
	}

	headers.Set(s2EncryptionKeyHeader, key.headerValue())
}
