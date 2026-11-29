//go:build linux

package activity

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
)

// SaveProviderProofForTest records in a run's activity log the provider proof the collector records for the Ralphex
// progress file at path after a provider batch: its session's digest, the file's identity, its size and the digest of
// its bytes. ABCP itself never calls it; it is for the tests of other packages (internal/relocation), which cannot reach
// the collector's own writer (collectBatch, Store.saveProof).
func SaveProviderProofForTest(storeRoot, run, registration, path string) error {
	file, err := openRegular(path, os.O_RDONLY, false)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, file, info.Size()); err != nil {
		return err
	}
	id := sessionID(path)
	proof := providerProof{Session: sourceID(id), Generation: identity(id, "test"), FileIdentity: generationFileID(file), Size: info.Size(),
		PrefixDigest: hex.EncodeToString(hash.Sum(nil))}
	if proof.FileIdentity == "" {
		return ErrUnavailable
	}
	store, err := OpenStore(storeRoot)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.saveProof(run, registration, proof)
}
