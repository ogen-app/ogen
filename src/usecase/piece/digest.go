package piece

import (
	"crypto/sha256"
	"encoding/hex"
)

// TextDigest is a post text's fingerprint, to tell later whether the text
// changed: a proposal written from it, or an offer made on it, is stale
// once the post's text no longer has it.
func TextDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}
