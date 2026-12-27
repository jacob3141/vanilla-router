// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"vanilla-router/internal/config"
)

// The recovery file takes a new router to the backups of the old one: servers and their keys, encrypted with a password.
// Without it the owner would have to set up every server again before the first restore.

const (
	recoveryFormat = "vanilla-router-recovery"
	recoveryRounds = 600_000 // as for the password of the web interface
	recoveryMinPw  = 12
)

// Recovery is the content of a recovery file.
type Recovery struct {
	Created    time.Time         `json:"created"`
	RouterName string            `json:"router_name"`
	LAN        string            `json:"lan"`
	Backup     config.Backup     `json:"backup"`
	Keys       map[string]string `json:"keys"` // server ID → private key
}

// SealedRecovery is the file.
type SealedRecovery struct {
	Format  string    `json:"format"`
	Version int       `json:"version"`
	Router  string    `json:"router"`
	Created time.Time `json:"created"`
	Rounds  int       `json:"rounds"`
	Salt    []byte    `json:"salt"`
	Nonce   []byte    `json:"nonce"`
	Data    []byte    `json:"data"`
}

func recoveryAEAD(password string, salt []byte, rounds int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, password, salt, rounds, 32)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Seal encrypts a recovery file.
func (r Recovery) Seal(password string) (*SealedRecovery, error) {
	if utf8.RuneCountInString(password) < recoveryMinPw {
		return nil, errors.New("The password must be at least 12 characters long.")
	}
	s := &SealedRecovery{Format: recoveryFormat, Version: 1, Router: r.RouterName, Created: r.Created, Rounds: recoveryRounds, Salt: make([]byte, 16)}
	rand.Read(s.Salt)
	aead, err := recoveryAEAD(password, s.Salt, s.Rounds)
	if err != nil {
		return nil, err
	}
	s.Nonce = make([]byte, aead.NonceSize())
	rand.Read(s.Nonce)
	plain, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	s.Data = aead.Seal(nil, s.Nonce, plain, []byte(recoveryFormat))
	return s, nil
}

// Open decrypts a recovery file.
func (s SealedRecovery) Open(password string) (*Recovery, error) {
	if s.Format != recoveryFormat || s.Rounds < 100_000 || s.Rounds > 10_000_000 {
		return nil, errors.New("This is not a recovery file of vanilla-router.")
	}
	if s.Version != 1 {
		return nil, errors.New("The recovery file comes from a newer version. Please update this router first.")
	}
	aead, err := recoveryAEAD(password, s.Salt, s.Rounds)
	if err != nil {
		return nil, err
	}
	if len(s.Nonce) != aead.NonceSize() {
		return nil, errors.New("This is not a recovery file of vanilla-router.")
	}
	plain, err := aead.Open(nil, s.Nonce, s.Data, []byte(recoveryFormat))
	if err != nil {
		return nil, errors.New("The password is wrong, or the file is damaged.")
	}
	var r Recovery
	if err := json.Unmarshal(plain, &r); err != nil {
		return nil, errors.New("The recovery file cannot be read.")
	}
	return &r, nil
}
