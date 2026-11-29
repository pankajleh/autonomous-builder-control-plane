//go:build linux

package activitytest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
)

// proof, record and logAnchor encode as the activity store's providerProof, logRecord and logAnchor do. The store
// checks every record and anchor when it opens the log, so a mismatch fails the tests that use this.
type proof struct {
	Session      string `json:"session"`
	Generation   string `json:"generation"`
	FileIdentity string `json:"file_identity"`
	Size         int64  `json:"size"`
	PrefixDigest string `json:"prefix_digest"`
}

type record struct {
	Provider *proof `json:"provider"`
	Checksum string `json:"checksum"`
}

type logAnchor struct {
	Generation string `json:"generation"`
	Physical   string `json:"physical"`
	Bytes      int64  `json:"bytes"`
	Tail       string `json:"tail"`
	Ordinal    uint64 `json:"ordinal"`
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func identity(parts ...string) string {
	encoded, _ := json.Marshal(parts)
	return digest(encoded)
}

// SaveProviderProof appends to run's activity log, in the service root serviceRoot, the provider proof the collector
// records for the Ralphex progress file at path after a provider batch (its session, the file's identity, its size and
// the digest of its bytes), chained to the log's last record, and moves the log's anchor to it. The store must not be
// open.
func SaveProviderProof(serviceRoot, run, path string) error {
	progress, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer progress.Close()
	content, err := io.ReadAll(progress)
	if err != nil {
		return err
	}
	session := activity.ProgressSession(path)
	p := proof{Session: session, Generation: identity(run, "test", session), FileIdentity: activity.ProgressFileIdentity(progress),
		Size: int64(len(content)), PrefixDigest: digest(content)}
	if p.FileIdentity == "" {
		return errors.New("the filesystem gives the progress file no identity")
	}
	logPath := activity.LogPath(serviceRoot, run)
	log, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	lines := bytes.Split(bytes.TrimSuffix(log, []byte("\n")), []byte("\n"))
	tail := digest(lines[0])
	if len(lines) > 1 {
		var last struct {
			Checksum string `json:"checksum"`
		}
		if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil || last.Checksum == "" {
			return errors.New("the log's last record has no checksum")
		}
		tail = last.Checksum
	}
	unchained, _ := json.Marshal(record{Provider: &p})
	line, _ := json.Marshal(record{Provider: &p, Checksum: identity(tail, digest(unchained))})
	file, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if _, err := file.Write(append(line, '\n')); err != nil {
		file.Close()
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	data, err := os.ReadFile(logPath + ".anchor.json")
	if err != nil {
		return err
	}
	var anchor logAnchor
	if err := json.Unmarshal(data, &anchor); err != nil {
		return err
	}
	var chained record
	_ = json.Unmarshal(line, &chained)
	anchor.Bytes, anchor.Tail = int64(len(log)+len(line)+1), chained.Checksum
	data, _ = json.Marshal(anchor)
	next := logPath + ".anchor.json.next"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(next, logPath+".anchor.json"); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(logPath))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
