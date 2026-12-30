package proxysdk

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SidechatResumeRecord is the plaintext sealed inside an opaque resumeRef.id.
type SidechatResumeRecord struct {
	SidechatID         string         `json:"sidechatId"`
	ParentSessionID    string         `json:"parentSessionId"`
	NativeSessionID    string         `json:"nativeSessionId"`
	Anchor             SidechatAnchor `json:"anchor"`
	SessionConfig      ConfigMap      `json:"sessionConfig"`
	TurnConfigOptions  []ConfigOption `json:"turnConfigOptions,omitempty"`
	TurnConfigRevision string         `json:"turnConfigRevision,omitempty"`
	CreatedAt          string         `json:"createdAt"`
}

type sidechatClosedEntry struct {
	SidechatID          string `json:"sidechatId"`
	ProviderDataDeleted *bool  `json:"providerDataDeleted"`
}

var sidechatDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type sidechatClosedFile struct {
	SchemaVersion int                            `json:"schemaVersion"`
	Closed        map[string]sidechatClosedEntry `json:"closed"`
}

// OpaqueSidechatResumeStore seals Side Chat resume records with AES-256-GCM
// (token format "v1.<iv>.<ciphertext>.<tag>") and tracks closed tombstones
// keyed by SHA-256 of canonical decoded token bytes, matching proxy-protocol's
// sidechat-resume-store.ts with fail-closed persistence.
type OpaqueSidechatResumeStore struct {
	mu      sync.Mutex
	dataDir string
	key     []byte
	closed  map[string]sidechatClosedEntry
}

// NewOpaqueSidechatResumeStore opens or initializes a store under dataDir.
// If dataDir is non-empty, key persistence failures fail closed.
// If dataDir is empty, an ephemeral in-memory key is used.
func NewOpaqueSidechatResumeStore(dataDir string) (*OpaqueSidechatResumeStore, error) {
	s := &OpaqueSidechatResumeStore{
		dataDir: dataDir,
		closed:  make(map[string]sidechatClosedEntry),
	}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create sidechat data dir: %w", err)
		}
	}
	unlock, err := s.lockAndLoad()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.initKey(); err != nil {
		return nil, err
	}
	return s, nil
}

// Lock a stable sibling, not the ledger inode replaced by each rename.
// Callers also hold mu once the store has been published.
func (s *OpaqueSidechatResumeStore) lockAndLoad() (func(), error) {
	if s.dataDir == "" {
		return func() {}, nil
	}
	path := filepath.Join(s.dataDir, "sidechat-resume.lock")
	deadline := time.Now().Add(5 * time.Second)
	for {
		unlock, err := trySidechatLock(path)
		if err != nil {
			return nil, fmt.Errorf("lock sidechat resume store: %w", err)
		}
		if unlock != nil {
			if err := s.loadClosed(); err != nil {
				unlock()
				return nil, err
			}
			return unlock, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out locking sidechat resume store")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *OpaqueSidechatResumeStore) initKey() error {
	keyPath := filepath.Join(s.dataDir, "sidechat-resume.key")
	if s.dataDir != "" {
		if err := s.readKey(keyPath); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	if s.dataDir != "" {
		f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			return s.readKey(keyPath)
		}
		if err != nil {
			return fmt.Errorf("create sidechat resume key: %w", err)
		}
		_, writeErr := f.WriteString(base64.RawURLEncoding.EncodeToString(key) + "\n")
		if err := errors.Join(writeErr, f.Close()); err != nil {
			_ = os.Remove(keyPath)
			return fmt.Errorf("write sidechat resume key: %w", err)
		}
	}
	s.key = key
	return nil
}

func (s *OpaqueSidechatResumeStore) readKey(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read sidechat resume key: %w", err)
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(decoded) != 32 {
		return errors.New("corrupt sidechat resume key file")
	}
	s.key = decoded
	return nil
}

func (s *OpaqueSidechatResumeStore) loadClosed() error {
	raw, err := os.ReadFile(filepath.Join(s.dataDir, "sidechat-closed.json"))
	if errors.Is(err, os.ErrNotExist) && len(s.closed) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sidechat tombstones: %w", err)
	}
	var doc sidechatClosedFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse sidechat tombstones: %w", err)
	}
	if doc.SchemaVersion != 1 || doc.Closed == nil {
		return errors.New("invalid sidechat tombstone ledger")
	}
	for digest, entry := range doc.Closed {
		if !sidechatDigestPattern.MatchString(digest) || entry.SidechatID == "" || entry.ProviderDataDeleted == nil {
			return errors.New("invalid sidechat tombstone entry")
		}
	}
	s.closed = doc.Closed
	return nil
}

func (s *OpaqueSidechatResumeStore) persistClosedLocked() error {
	if s.dataDir == "" {
		return nil
	}
	raw, err := MarshalCompactJSON(sidechatClosedFile{
		SchemaVersion: 1,
		Closed:        s.closed,
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dataDir, "sidechat-closed.*.tmp")
	if err != nil {
		return fmt.Errorf("create sidechat tombstones: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(append(raw, '\n'))
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return fmt.Errorf("write sidechat tombstones: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(s.dataDir, "sidechat-closed.json")); err != nil {
		return fmt.Errorf("persist sidechat tombstones: %w", err)
	}
	return nil
}

func decodeCanonicalToken(token string) (iv, ct, tag []byte, digest string, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return nil, nil, nil, "", ErrSidechatUnavailable("Invalid Side Chat resume reference.")
	}
	// Strict RawURLEncoding rejects padding, whitespace, and non-canonical trailing bits.
	dec := base64.RawURLEncoding.Strict()
	iv, err1 := dec.DecodeString(parts[1])
	ct, err2 := dec.DecodeString(parts[2])
	tag, err3 := dec.DecodeString(parts[3])
	if err1 != nil || err2 != nil || err3 != nil || len(iv) != 12 || len(tag) != 16 {
		return nil, nil, nil, "", ErrSidechatUnavailable("Malformed Side Chat resume reference.")
	}
	canonical := fmt.Sprintf("v1.%s.%s.%s",
		base64.RawURLEncoding.EncodeToString(iv),
		base64.RawURLEncoding.EncodeToString(ct),
		base64.RawURLEncoding.EncodeToString(tag),
	)
	if canonical != token {
		return nil, nil, nil, "", ErrSidechatUnavailable("Non-canonical Side Chat resume reference.")
	}
	sum := sha256.Sum256([]byte(canonical))
	return iv, ct, tag, hex.EncodeToString(sum[:]), nil
}

// Seal encrypts rec into an opaque v1.<iv>.<ciphertext>.<tag> token.
func (s *OpaqueSidechatResumeStore) Seal(rec SidechatResumeRecord) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	plaintext, err := MarshalCompactJSON(rec)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, plaintext, nil)
	tagStart := len(sealed) - gcm.Overhead()
	ct := sealed[:tagStart]
	tag := sealed[tagStart:]
	return fmt.Sprintf("v1.%s.%s.%s",
		base64.RawURLEncoding.EncodeToString(iv),
		base64.RawURLEncoding.EncodeToString(ct),
		base64.RawURLEncoding.EncodeToString(tag),
	), nil
}

// Unseal decrypts an opaque resume token and verifies it has not been closed.
func (s *OpaqueSidechatResumeStore) Unseal(token string) (SidechatResumeRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	iv, ct, tag, digest, err := decodeCanonicalToken(token)
	if err != nil {
		return SidechatResumeRecord{}, false, err
	}
	unlock, err := s.lockAndLoad()
	if err != nil {
		return SidechatResumeRecord{}, false, err
	}
	unlock()
	if _, isClosed := s.closed[digest]; isClosed {
		return SidechatResumeRecord{}, true, ErrSessionClosed("Side Chat has already been closed.")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return SidechatResumeRecord{}, false, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return SidechatResumeRecord{}, false, err
	}
	combined := append(append([]byte(nil), ct...), tag...)
	plain, err := gcm.Open(nil, iv, combined, nil)
	if err != nil {
		return SidechatResumeRecord{}, false, ErrSidechatUnavailable("Unable to verify Side Chat resume reference.")
	}
	var rec SidechatResumeRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return SidechatResumeRecord{}, false, errors.New("corrupt sidechat resume payload")
	}
	return rec, false, nil
}

// MarkClosed records a permanent tombstone for token and persists it fail-closed.
func (s *OpaqueSidechatResumeStore) MarkClosed(token, sidechatID string, providerDataDeleted bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, _, digest, err := decodeCanonicalToken(token)
	if err != nil {
		return err
	}
	if sidechatID == "" {
		return errors.New("missing sidechat ID")
	}
	unlock, err := s.lockAndLoad()
	if err != nil {
		return err
	}
	defer unlock()
	prev, hadPrev := s.closed[digest]
	if hadPrev && prev.SidechatID != sidechatID {
		return ErrSidechatUnavailable("Side Chat resume reference belongs to another Side Chat.")
	}
	if hadPrev && *prev.ProviderDataDeleted {
		return nil
	}
	s.closed[digest] = sidechatClosedEntry{
		SidechatID:          sidechatID,
		ProviderDataDeleted: &providerDataDeleted,
	}
	if err := s.persistClosedLocked(); err != nil {
		if hadPrev {
			s.closed[digest] = prev
		} else {
			delete(s.closed, digest)
		}
		return err
	}
	return nil
}

// IsClosed reports whether token has already been closed.
func (s *OpaqueSidechatResumeStore) IsClosed(token string) (bool, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, _, digest, err := decodeCanonicalToken(token)
	if err != nil {
		return false, false, ""
	}
	// This lookup has no error channel. Keep known tombstones on read failure;
	// Unseal and MarkClosed independently require a fresh, valid ledger.
	if unlock, err := s.lockAndLoad(); err == nil {
		unlock()
	}
	entry, ok := s.closed[digest]
	return ok, ok && *entry.ProviderDataDeleted, entry.SidechatID
}
