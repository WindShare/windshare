// Package stageproof binds durable progress to the original writer or, where
// file numbers are volatile, to the exact bytes covered by the checkpoint.
package stageproof

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"github.com/windshare/windshare/core/content"
)

// A sample mismatch can disprove reuse, but a sample match cannot establish
// ownership. Keep the independent evidence tagged across replay and compaction.
type Proof string

const (
	nativeProofPrefix   = "native-v1:"
	coverageProofPrefix = "coverage-v1:"
)

func Native(key string) Proof {
	sum := sha256.Sum256([]byte(key))
	return Proof(nativeProofPrefix + hex.EncodeToString(sum[:]))
}

func (p Proof) Valid() bool {
	digest, ok := strings.CutPrefix(string(p), nativeProofPrefix)
	if !ok {
		digest, ok = strings.CutPrefix(string(p), coverageProofPrefix)
	}
	if !ok || len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (p Proof) ByContent() bool { return strings.HasPrefix(string(p), coverageProofPrefix) }

// Identify returns an empty proof only when the provider cannot supply a
// persistent file ID. An I/O failure must never change the chosen method.
type Identify func(*os.File) (Proof, error)

// The writer stays open for the whole transaction. Cache its identity, never
// an identity read back through the .part name, which may already be displaced.
type Witness struct {
	native Proof
	runs   map[uint64]*rangeDigest
}

func (w *Witness) Capture(ctx context.Context, file *os.File, ranges []content.Range, identify Identify) (Proof, error) {
	if w.native != "" {
		return w.native, nil
	}
	if w.runs == nil {
		id, err := identify(file)
		if err != nil {
			return "", err
		}
		if id != "" {
			w.native = id
			return id, nil
		}
	}
	return w.coverage(ctx, file, ranges)
}

// Verify returns the validated rolling state so a resumed transfer can
// continue hashing new bytes without rescanning old ranges at the next sync.
func (p Proof) Verify(ctx context.Context, file *os.File, ranges []content.Range, identify Identify) (Witness, bool, error) {
	var w Witness
	if !p.ByContent() {
		id, err := identify(file)
		if err != nil {
			return w, false, err
		}
		if id == "" {
			return w, false, errors.New("osfs: native stage identity unavailable")
		}
		w.native = id
		return w, id == p, nil
	}
	current, err := w.coverage(ctx, file, ranges)
	return w, err == nil && current == p, err
}
