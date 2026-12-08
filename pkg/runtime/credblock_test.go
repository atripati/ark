package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The credential itself must never reach disk — only its hash.
func TestCredentialBlocks_NeverStoresSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "blocks.json")
	secret := "ghp_SUPERSECRETTOKENVALUE123"

	cb := LoadCredentialBlocks(path)
	if err := cb.Block("github", secret, "bad credentials"); err != nil {
		t.Fatalf("Block: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatal("the credential was written to disk — it must only ever be hashed")
	}
}

// A blocked credential must be recognized on reload.
func TestCredentialBlocks_PersistsAcrossLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.json")
	secret := "ghp_TOKEN_AAAAAAAAAAAAAAAA"

	cb := LoadCredentialBlocks(path)
	_ = cb.Block("github", secret, "expired")

	reloaded := LoadCredentialBlocks(path)
	blocked, advice := reloaded.IsBlocked("github", secret)
	if !blocked {
		t.Fatal("a blocked credential must still be blocked after reload")
	}
	if advice != "expired" {
		t.Errorf("advice = %q, want %q", advice, "expired")
	}
}

// This is the recovery property: because the key is a hash of the credential,
// supplying a corrected credential simply does not match any block. There is no
// stale flag to clear by hand and no way to stay blocked after fixing the token.
func TestCredentialBlocks_NewCredentialAutomaticallyUnblocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.json")
	cb := LoadCredentialBlocks(path)
	_ = cb.Block("github", "ghp_OLD_BAD_TOKEN_VALUE_1", "expired")

	if blocked, _ := cb.IsBlocked("github", "ghp_OLD_BAD_TOKEN_VALUE_1"); !blocked {
		t.Fatal("the bad credential should be blocked")
	}
	if blocked, _ := cb.IsBlocked("github", "ghp_NEW_GOOD_TOKEN_VALUE"); blocked {
		t.Error("a different credential must not be blocked — recovery must be automatic")
	}
}

// Same secret under a different provider is a different key.
func TestCredentialBlocks_ScopedByProvider(t *testing.T) {
	cb := LoadCredentialBlocks(filepath.Join(t.TempDir(), "blocks.json"))
	_ = cb.Block("github", "shared-value", "bad")

	if blocked, _ := cb.IsBlocked("openai", "shared-value"); blocked {
		t.Error("a block must not leak across providers")
	}
}

// An empty credential is not blockable — there is nothing to key on.
func TestCredentialBlocks_EmptySecretIsNeverBlocked(t *testing.T) {
	cb := LoadCredentialBlocks(filepath.Join(t.TempDir(), "blocks.json"))
	if err := cb.Block("github", "", "bad"); err != nil {
		t.Fatalf("Block with empty secret: %v", err)
	}
	if blocked, _ := cb.IsBlocked("github", ""); blocked {
		t.Error("an empty credential must never be reported as blocked")
	}
}

// A block must not be permanent: a token can be reinstated upstream without its
// text changing.
func TestCredentialBlocks_PruneExpiresOldBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.json")
	cb := LoadCredentialBlocks(path)
	_ = cb.Block("github", "ghp_TOKEN_BBBBBBBBBBBBBBBB", "expired")

	cb.Prune(24 * time.Hour) // nothing is old yet
	if cb.Count() != 1 {
		t.Fatalf("recent block should survive pruning, count = %d", cb.Count())
	}

	cb.Prune(-time.Second) // everything is now "older than" the cutoff
	if cb.Count() != 0 {
		t.Errorf("expired block should be pruned, count = %d", cb.Count())
	}
}

// A missing block file must fail open: refusing to run with a good credential is
// worse than paying for one wasted call.
func TestCredentialBlocks_MissingFileFailsOpen(t *testing.T) {
	cb := LoadCredentialBlocks(filepath.Join(t.TempDir(), "does-not-exist.json"))
	if cb == nil {
		t.Fatal("a missing file must yield a usable, empty block set")
	}
	if blocked, _ := cb.IsBlocked("github", "anything"); blocked {
		t.Error("nothing should be blocked when no block file exists")
	}
}

func TestRedactSecrets(t *testing.T) {
	cases := []struct {
		in       string
		mustNot  string
		mustKeep string
	}{
		{
			in:       `GET https://api.github.com/search?q=go&access_token=ghp_ABCDEFGHIJKLMNOP1234 returned 401`,
			mustNot:  "ghp_ABCDEFGHIJKLMNOP1234",
			mustKeep: "access_token=",
		},
		{
			in:       `Authorization: Bearer sk-proj-abcdefghijklmnopqrstuv`,
			mustNot:  "sk-proj-abcdefghijklmnopqrstuv",
			mustKeep: "Bearer",
		},
		{
			in:       `openai returned 401: invalid key sk-proj-XXXXXXXXXXXXXXXXXXXX`,
			mustNot:  "sk-proj-XXXXXXXXXXXXXXXXXXXX",
			mustKeep: "401",
		},
	}
	for _, c := range cases {
		got := redactSecrets(c.in)
		if strings.Contains(got, c.mustNot) {
			t.Errorf("secret survived redaction in %q -> %q", c.in, got)
		}
		if !strings.Contains(got, c.mustKeep) {
			t.Errorf("redaction destroyed useful context %q in %q -> %q", c.mustKeep, c.in, got)
		}
	}
}

// Redaction must leave harmless diagnostics intact.
func TestRedactSecrets_LeavesCleanTextAlone(t *testing.T) {
	msg := `GET https://api.github.com/repos/x/y returned 401: Bad credentials`
	if got := redactSecrets(msg); got != msg {
		t.Errorf("clean message was altered:\n in: %q\nout: %q", msg, got)
	}
}
