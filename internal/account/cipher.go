package account

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

var (
	ErrDecrypt = errors.New("decrypt failed")
)

const (
	secretMagic = "PACTUM1"
	secretAlg   = byte(1)
)

type encryptedCredential struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
}

func canonicalCredential(c broker.Credential) ([]byte, error) {
	if c.Username == "" && c.Password == "" && c.APIKey == "" {
		return nil, errors.New("empty credential")
	}
	return json.Marshal(encryptedCredential{Username: c.Username, Password: c.Password, APIKey: c.APIKey})
}

func secretAAD(brokerType contract.BrokerType, accountKey contract.AccountKey, keyID string) []byte {
	return []byte("pactum.secret.v1\x00" + string(brokerType) + "\x00" + string(accountKey) + "\x00" + keyID)
}

// EncryptSecret encrypts a credential with the keyring default key.
func EncryptSecret(kr *Keyring, brokerType contract.BrokerType, accountKey contract.AccountKey, cred broker.Credential) ([]byte, string, error) {
	keyID := kr.defaultID
	key, ok := kr.Key(keyID)
	if !ok {
		return nil, "", fmt.Errorf("default key %q not found", keyID)
	}
	plaintext, err := canonicalCredential(cred)
	if err != nil {
		return nil, "", err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	ct := gcm.Seal(nil, nonce, plaintext, secretAAD(brokerType, accountKey, keyID))
	if len(keyID) > 32 {
		return nil, "", errors.New("key_id too long")
	}
	out := make([]byte, 0, len(secretMagic)+1+1+len(keyID)+len(nonce)+len(ct))
	out = append(out, []byte(secretMagic)...)
	out = append(out, secretAlg, byte(len(keyID)))
	out = append(out, []byte(keyID)...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, keyID, nil
}

type sealedSecret struct {
	keyID string
	nonce []byte
	ct    []byte
}

func parseSealed(raw []byte) (sealedSecret, error) {
	if len(raw) < len(secretMagic)+2+12+16 {
		return sealedSecret{}, ErrDecrypt
	}
	if string(raw[:len(secretMagic)]) != secretMagic {
		return sealedSecret{}, ErrDecrypt
	}
	if raw[len(secretMagic)] != secretAlg {
		return sealedSecret{}, ErrDecrypt
	}
	keyLen := int(raw[len(secretMagic)+1])
	if keyLen < 1 || keyLen > 32 {
		return sealedSecret{}, ErrDecrypt
	}
	off := len(secretMagic) + 2
	if len(raw) < off+keyLen+12+16 {
		return sealedSecret{}, ErrDecrypt
	}
	keyID := string(raw[off : off+keyLen])
	if !keyIDPattern.MatchString(keyID) {
		return sealedSecret{}, ErrDecrypt
	}
	off += keyLen
	nonce := append([]byte(nil), raw[off:off+12]...)
	off += 12
	ct := append([]byte(nil), raw[off:]...)
	if len(ct) < 16 {
		return sealedSecret{}, ErrDecrypt
	}
	return sealedSecret{keyID: keyID, nonce: nonce, ct: ct}, nil
}

// DecryptSecret decrypts and validates the credential; any failure returns ErrDecrypt.
func DecryptSecret(kr *Keyring, brokerType contract.BrokerType, accountKey contract.AccountKey, raw []byte, expectedKeyID string) (broker.Credential, error) {
	sealed, err := parseSealed(raw)
	if err != nil {
		return broker.Credential{}, ErrDecrypt
	}
	if expectedKeyID != "" && sealed.keyID != expectedKeyID {
		return broker.Credential{}, ErrDecrypt
	}
	key, ok := kr.Key(sealed.keyID)
	if !ok {
		return broker.Credential{}, ErrDecrypt
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return broker.Credential{}, ErrDecrypt
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return broker.Credential{}, ErrDecrypt
	}
	plain, err := gcm.Open(nil, sealed.nonce, sealed.ct, secretAAD(brokerType, accountKey, sealed.keyID))
	if err != nil || len(plain) == 0 {
		return broker.Credential{}, ErrDecrypt
	}
	var ec encryptedCredential
	if err := json.Unmarshal(plain, &ec); err != nil {
		return broker.Credential{}, ErrDecrypt
	}
	cred := broker.Credential{Username: ec.Username, Password: ec.Password, APIKey: ec.APIKey}
	if cred.Username == "" && cred.Password == "" && cred.APIKey == "" {
		return broker.Credential{}, ErrDecrypt
	}
	return cred, nil
}

// Fingerprint computes HMAC-SHA256 over domain||broker_type||identity.
func Fingerprint(key [32]byte, brokerType contract.BrokerType, identity string) [32]byte {
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("pactum.identity.v1\x00"))
	mac.Write([]byte(brokerType))
	mac.Write([]byte{0})
	mac.Write([]byte(identity))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func IdentityValue(brokerType contract.BrokerType, cred broker.Credential) string {
	if brokerType == contract.BrokerEMTL {
		return cred.Username
	}
	return cred.APIKey
}

type FingerprintCandidate struct {
	KeyID string
	Value [32]byte
}

func FingerprintCandidates(kr *Keyring, brokerType contract.BrokerType, identity string) []FingerprintCandidate {
	var out []FingerprintCandidate
	for _, id := range kr.IDs() {
		k, _ := kr.Key(id)
		out = append(out, FingerprintCandidate{KeyID: id, Value: Fingerprint(k, brokerType, identity)})
	}
	return out
}

// APIKeyHash returns SHA-256 for caller API keys.
func APIKeyHash(key string) [32]byte { return sha256.Sum256([]byte(key)) }

func NewID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s_%x", prefix, b[:]), nil
}

var _ = time.Now
