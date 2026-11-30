package builderpool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// Builder slots are leases with epochs, not flocks (§6.2): a slot's life is tied to a remote machine's heartbeats and
// to the run's owner, and an epoch is what refuses a late builder. Epoch = generation × 2^32 + n, n counting this
// start's dispatches, so every epoch is higher than any before it, with one sync per start.

const (
	// FolderName is the pool's folder in the service root.
	FolderName     = "builders"
	generationName = "generation"
	leasesName     = "leases"
	// previousLeasesName holds the previous start's lease files, set aside for whoever looks into a restart; only the
	// last set. PR 4 reads none: its generation fences them, and each run's resume dispatches afresh.
	previousLeasesName = "leases.previous"
	socketName         = "dispatch.sock"
	maxSocketPath      = 107
	maxStateBytes      = 4 << 10
	leaseKind          = "BuilderSlotLeaseV1"
	generationKind     = "BuilderPoolGenerationV1"
	leaseReserved      = "reserved"
	leaseDispatched    = "dispatched"
	leaseReleasing     = "releasing"
)

// GenerationV1 is <service root>/builders/generation.
type GenerationV1 struct {
	Kind       string `json:"kind"`
	Generation uint64 `json:"generation"`
	StartedAt  string `json:"started_at"`
}

// LeaseV1 is one builder slot lease, <service root>/builders/leases/<sha256(run)>.json.
type LeaseV1 struct {
	Kind         string    `json:"kind"`
	RunID        string    `json:"run_id"`
	OwnerLeaseID string    `json:"owner_lease_id"`
	InstanceID   string    `json:"instance_id"`
	Slot         int       `json:"slot"`
	DispatchID   string    `json:"dispatch_id"`
	Epoch        uint64    `json:"epoch"`
	State        string    `json:"state"`
	At           time.Time `json:"at"`
}

// privateFolder makes path 0700 when it is not there and requires a real folder of this user no one else may open.
func privateFolder(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is not a private folder of this user (0700)", path)
	}
	return nil
}

// nextGeneration reads the generation file, writes the next one whole and synced, and answers it. It runs before the
// listener and the socket start.
func nextGeneration(root string, now time.Time) (uint64, error) {
	path := filepath.Join(root, generationName)
	var current GenerationV1
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return 0, err
	default:
		if len(data) > maxStateBytes || strictjson.Decode(data, &current) != nil || current.Kind != generationKind {
			return 0, errors.New("the builder pool's generation file does not decode")
		}
	}
	if current.Generation >= 1<<31 {
		return 0, errors.New("the builder pool's generation is exhausted")
	}
	next := GenerationV1{Kind: generationKind, Generation: current.Generation + 1, StartedAt: now.UTC().Format(time.RFC3339Nano)}
	if err := writeWhole(root, generationName, next); err != nil {
		return 0, err
	}
	return next.Generation, nil
}

// writeWhole writes value as name in folder: a temp file, synced, renamed over name, the folder synced.
func writeWhole(folder, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(folder, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	_, writeErr := temp.Write(append(data, '\n'))
	err = errors.Join(writeErr, temp.Chmod(0o600), temp.Sync(), temp.Close())
	if err == nil {
		err = os.Rename(temp.Name(), filepath.Join(folder, name))
	}
	if err != nil {
		os.Remove(temp.Name())
		return err
	}
	return syncFolder(folder)
}

func syncFolder(folder string) error {
	dir, err := os.Open(folder)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func leaseName(runID string) string {
	sum := sha256.Sum256([]byte(runID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func writeLease(root string, lease LeaseV1) error {
	lease.Kind = leaseKind
	return writeWhole(filepath.Join(root, leasesName), leaseName(lease.RunID), lease)
}

func removeLease(root, runID string) error {
	err := os.Remove(filepath.Join(root, leasesName, leaseName(runID)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncFolder(filepath.Join(root, leasesName))
}

// setAsideLeases moves the lease files the previous serve left into leases.previous (replacing the set an older start
// left there) and starts this one with an empty leases folder. Their generation is fenced, so none of them can act;
// they are kept to be looked at (PR 4's resume dispatches afresh, reading none). A start that finds no lease file leaves leases.previous as it is (Stream B's review of PR
// 2: a restart with nothing leased must not throw away the set an earlier start kept), and removes only a write's
// leftovers. It answers how many there were.
func setAsideLeases(root string) (int, error) {
	folder, previous := filepath.Join(root, leasesName), filepath.Join(root, previousLeasesName)
	if err := privateFolder(folder); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return 0, err
	}
	kept := 0
	var leftovers []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") && !strings.HasPrefix(entry.Name(), ".") {
			return 0, fmt.Errorf("the builder pool's lease folder holds %q, which it did not write", entry.Name())
		}
		if strings.HasPrefix(entry.Name(), ".") {
			leftovers = append(leftovers, entry.Name())
			continue
		}
		kept++
	}
	if kept == 0 {
		for _, name := range leftovers {
			if err := os.Remove(filepath.Join(folder, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		}
		return 0, syncFolder(folder)
	}
	if err := os.RemoveAll(previous); err != nil {
		return 0, err
	}
	if err := os.Rename(folder, previous); err != nil {
		return 0, err
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return 0, err
	}
	return kept, syncFolder(root)
}

// SocketPath answers the dispatch socket's path in a service root.
func SocketPath(serviceRoot string) string {
	return filepath.Join(serviceRoot, FolderName, socketName)
}
