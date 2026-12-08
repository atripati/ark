package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"sync"
	"time"
)

// CredentialBlock records that a specific credential was proven invalid, so that
// later runs can refuse immediately instead of paying for a call that cannot
// succeed.
//
// The credential itself is NEVER stored. The record is keyed by a SHA-256 hash,
// which gives two properties at once:
//
//  1. Nothing secret is written to disk, so the block file is safe to keep
//     alongside other project state.
//  2. Recovery is automatic. A corrected credential hashes differently, so it
//     simply does not match any block — there is no stale flag to clear by hand
//     and no way to stay blocked after fixing the problem.
type CredentialBlock struct {
	Provider  string    `json:"provider"`
	Hash      string    `json:"hash"`
	Advice    string    `json:"advice"`
	BlockedAt time.Time `json:"blocked_at"`
}

// CredentialBlocks is a small persistent set of proven-bad credentials.
type CredentialBlocks struct {
	mu     sync.Mutex
	path   string
	blocks map[string]CredentialBlock // key -> block
}

// HashCredential returns the stable, non-reversible key for a credential.
// Only a prefix of the digest is kept: it is long enough that collisions are not
// a practical concern for a per-project file, and short enough to stay readable
// in the stored JSON.
func HashCredential(provider, secret string) string {
	sum := sha256.Sum256([]byte(provider + "\x00" + secret))
	return provider + ":" + hex.EncodeToString(sum[:])[:16]
}

// LoadCredentialBlocks reads the block file. A missing or unreadable file is not
// an error — it simply means nothing is blocked, which is the safe default:
// failing open here costs one wasted call, whereas failing closed could refuse
// to run with a perfectly good credential.
func LoadCredentialBlocks(path string) *CredentialBlocks {
	cb := &CredentialBlocks{path: path, blocks: make(map[string]CredentialBlock)}
	data, err := os.ReadFile(path)
	if err != nil {
		return cb
	}
	var list []CredentialBlock
	if err := json.Unmarshal(data, &list); err != nil {
		return cb
	}
	for _, b := range list {
		cb.blocks[b.Hash] = b
	}
	return cb
}

// IsBlocked reports whether this exact credential has already been proven bad,
// and returns the advice recorded at the time it failed.
func (c *CredentialBlocks) IsBlocked(provider, secret string) (bool, string) {
	if c == nil || secret == "" {
		return false, ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.blocks[HashCredential(provider, secret)]
	if !ok {
		return false, ""
	}
	return true, b.Advice
}

// Block records a credential as proven invalid and persists the change.
func (c *CredentialBlocks) Block(provider, secret, advice string) error {
	if c == nil || secret == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	key := HashCredential(provider, secret)
	if _, exists := c.blocks[key]; exists {
		return nil // already recorded
	}
	c.blocks[key] = CredentialBlock{
		Provider:  provider,
		Hash:      key,
		Advice:    advice,
		BlockedAt: time.Now(),
	}
	return c.saveLocked()
}

// Count reports how many credentials are currently blocked.
func (c *CredentialBlocks) Count() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.blocks)
}

// Prune drops blocks older than maxAge. Credentials can be re-enabled upstream
// without their text changing — a revoked token can be reinstated, a scope can
// be granted — so a block must not be permanent on the strength of one failure.
func (c *CredentialBlocks) Prune(maxAge time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	cutoff := time.Now().Add(-maxAge)
	changed := false
	for k, b := range c.blocks {
		if b.BlockedAt.Before(cutoff) {
			delete(c.blocks, k)
			changed = true
		}
	}
	if changed {
		_ = c.saveLocked()
	}
}

// saveLocked writes the block file. Caller must hold c.mu.
func (c *CredentialBlocks) saveLocked() error {
	if c.path == "" {
		return nil
	}
	list := make([]CredentialBlock, 0, len(c.blocks))
	for _, b := range c.blocks {
		list = append(list, b)
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, data, 0600)
}