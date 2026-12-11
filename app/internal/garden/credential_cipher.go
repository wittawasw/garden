package garden

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
)

// Link a fully written key into place. Concurrent first writes must use the same key.
func (s *Store) credentialCipher(create bool) (cipher.AEAD, error) {
	path := filepath.Join(s.dir, "credential.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		f, err := os.CreateTemp(s.dir, ".credential-key-")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(key)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return nil, err
		}
		if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		return s.credentialCipher(false)
	}
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type sealedCredential struct{ Nonce, Ciphertext []byte }

func (s *Store) sealCredential(kind, provider string, data []byte) (sealedCredential, error) {
	var sealed sealedCredential
	box, err := s.credentialCipher(true)
	if err != nil {
		return sealed, err
	}
	sealed.Nonce = make([]byte, box.NonceSize())
	if _, err = rand.Read(sealed.Nonce); err != nil {
		return sealed, err
	}
	sealed.Ciphertext = box.Seal(nil, sealed.Nonce, data, []byte(kind+"/"+provider))
	return sealed, nil
}
