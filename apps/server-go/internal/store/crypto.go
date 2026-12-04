package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"golang.org/x/crypto/scrypt"
)

const blobVersion byte = 1

type databaseCrypto struct {
	aead     cipher.AEAD
	indexKey []byte
}

func deriveKeys(token string, salt []byte) (databaseCrypto, error) {
	material, err := scrypt.Key([]byte(token), slices.Concat(salt, []byte("email2api:v1")), 16384, 8, 1, 64)
	if err != nil {
		return databaseCrypto{}, err
	}
	block, err := aes.NewCipher(material[:32])
	if err != nil {
		return databaseCrypto{}, err
	}
	aead, err := cipher.NewGCM(block)
	return databaseCrypto{aead: aead, indexKey: material[32:]}, err
}

func (c databaseCrypto) encrypt(value any) (ciphertext, error) {
	plaintext, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, c.aead.NonceSize())
	rand.Read(nonce)
	sealed := c.aead.Seal(nil, nonce, plaintext, nil)
	tag := len(sealed) - c.aead.Overhead()
	// Node stores the GCM tag before the ciphertext.
	return slices.Concat([]byte{blobVersion}, nonce, sealed[tag:], sealed[:tag]), nil
}

func (c databaseCrypto) decrypt(blob []byte, dest any) error {
	nonceEnd := 1 + c.aead.NonceSize()
	tagEnd := nonceEnd + c.aead.Overhead()
	if len(blob) < tagEnd || blob[0] != blobVersion {
		return errors.New("invalid encrypted payload")
	}
	plaintext, err := c.aead.Open(nil, blob[1:nonceEnd], slices.Concat(blob[tagEnd:], blob[nonceEnd:tagEnd]), nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(plaintext, dest)
}

func (c databaseCrypto) verify(check []byte) error {
	var value string
	if c.decrypt(check, &value) != nil || value != keyCheck {
		return ErrDatabaseToken
	}
	return nil
}

func (c databaseCrypto) mailboxKey(path string) string {
	return c.fingerprint("mailbox:\x00" + path)
}

func (c databaseCrypto) fingerprint(value string) string {
	mac := hmac.New(sha256.New, c.indexKey)
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}
