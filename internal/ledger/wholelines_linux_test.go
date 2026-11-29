//go:build linux

package ledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// WholeLines (GET /v1/capacity, docs/plans/capacity-read.md) reads a ledger while another holds its lock, as a run does
// while it appends, without waiting for it; a line being appended (no newline yet) is left out; a replaced ledger is
// refused as Snapshot refuses it.
func TestWholeLinesReadsWithoutTheLockAndLeavesOutALineBeingAppended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger", "events.jsonl")
	writer, err := NewJSONLLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	first, _ := NewEvent("run-1", "RUN_CREATED", "control-plane", "governed-runner")
	if err := writer.Append(first); err != nil {
		t.Fatal(err)
	}
	generation, err := writer.PhysicalGeneration()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenRegisteredReadOnlyJSONLLedger(path, generation)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	complete, identity, err := reader.Snapshot()
	if err != nil {
		t.Fatal(err)
	}

	// The run holds its ledger's lock and has written half a line.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"schema_version":1,"event_id":"half`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	lines, linesIdentity, err := reader.WholeLines()
	if err != nil || !bytes.Equal(lines, complete) || linesIdentity != identity || time.Since(started) > time.Second {
		t.Fatalf("whole lines under a held lock = %q %q %v after %s", lines, linesIdentity, err, time.Since(started))
	}
	if _, _, err := reader.Snapshot(); err == nil || !bytes.Contains([]byte(err.Error()), []byte("lock is busy")) {
		t.Fatalf("a snapshot waits for the lock and gives up: %v", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	// A ledger with no whole line yet reads empty.
	emptyPath := filepath.Join(t.TempDir(), "ledger", "events.jsonl")
	empty, err := NewJSONLLedger(emptyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	emptyGeneration, err := empty.PhysicalGeneration()
	if err != nil {
		t.Fatal(err)
	}
	emptyReader, err := OpenRegisteredReadOnlyJSONLLedger(emptyPath, emptyGeneration)
	if err != nil {
		t.Fatal(err)
	}
	defer emptyReader.Close()
	if lines, _, err := emptyReader.WholeLines(); err != nil || len(lines) != 0 {
		t.Fatalf("an empty ledger's whole lines = %q %v", lines, err)
	}

	// The ledger's name moved to another file: refused.
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, complete, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reader.WholeLines(); err == nil {
		t.Fatal("a replaced ledger was read")
	}
	var nilReader *ReadOnlyJSONLLedger
	if _, _, err := nilReader.WholeLines(); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a nil reader = %v", err)
	}
}
