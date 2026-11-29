//go:build linux

package relocation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// fixture is a runtime folder laid out as the live host's: runtime/service (the service root), runtime/ledger/<run> and
// runtime/evidence/<run>, every anchor written by the package that owns it.
type fixture struct {
	base, runtime, root, ledgers, evidence, manifest string
	runs                                             []string
}

func digestText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func buildFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fixture{base: base, runtime: filepath.Join(base, "runtime"), runs: []string{"admission-run-a", "admission-run-b"}}
	f.root, f.ledgers, f.evidence = filepath.Join(f.runtime, "service"), filepath.Join(f.runtime, "ledger"), filepath.Join(f.runtime, "evidence")
	f.manifest = filepath.Join(base, "manifest.json")
	for _, path := range []string{f.root, f.ledgers, f.evidence} {
		mkdir(t, path)
	}
	catalog, err := runtimecatalog.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	process, err := recovery.CaptureProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	registrations := map[string]runtimecatalog.RunRegistrationV1{}
	for _, run := range f.runs {
		ledgerPath := filepath.Join(f.ledgers, run, "events.jsonl")
		events, err := ledger.NewJSONLLedger(ledgerPath)
		if err != nil {
			t.Fatal(err)
		}
		created, _ := ledger.NewEvent(run, "RUN_CREATED", "controller", "test")
		created.StateTo, created.StateFrom = "", ""
		if err := events.Append(created); err != nil {
			t.Fatal(err)
		}
		validated, _ := ledger.NewEvent(run, "STATE_TRANSITION", "controller", "test")
		validated.StateFrom, validated.StateTo = domain.StateRunCreated, domain.StateAuthorityValidated
		if err := events.Append(validated); err != nil {
			t.Fatal(err)
		}
		events.Close()
		evidence := filepath.Join(f.evidence, run)
		mkdir(t, evidence)
		registration, err := runtimecatalog.NewRunRegistrationV1(run, "repository-"+run, digestText("authority-"+run), ledgerPath, evidence, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := catalog.RegisterRun(registration); err != nil {
			t.Fatal(err)
		}
		registrations[run] = registration
		attempt, _ := runtimecatalog.NewAttemptRegistrationV1(run, "attempt-1", digestText("authority-"+run), now)
		if err := catalog.RegisterAttempt(attempt); err != nil {
			t.Fatal(err)
		}
		lease, err := catalog.InstallOwnerLease(run, "attempt-1", process)
		if err != nil {
			t.Fatal(err)
		}
		guard, err := catalog.AcquireOwnerLeaseGuard(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guard.MarkClosing(lease.LeaseID, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := guard.Retire(lease.LeaseID); err != nil {
			t.Fatal(err)
		}
		guard.Close()
	}
	catalog.Close()
	journal, err := actioncontrol.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range f.runs {
		input := actioncontrol.ReceiptInput{PrincipalID: "service-principal", PrincipalType: "service", RequestID: "request-" + run,
			RequestSHA256: digestText("request-" + run), Action: "cancel", RunID: run, AttemptID: "attempt-1", ExpectedState: "IMPLEMENTING",
			ExpectedRevision: digestText("revision"), Payload: json.RawMessage(`{}`), StateTransitionID: "transition-" + run}
		if _, _, err := journal.CreateReceipt(context.Background(), input, func(uint64) (actioncontrol.AdmissionBinding, error) {
			return actioncontrol.AdmissionBinding{OwnerLeaseID: digestText("lease-" + run)}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	journal.Close()
	if err := actioncontrol.VerifyRelocatedResourceGuard(f.root); err != nil { // opening the guard creates it
		t.Fatal(err)
	}
	store, err := activity.OpenStore(f.root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range f.runs {
		for index := 0; index < 3; index++ {
			event := activity.Event{SchemaVersion: "ActivityEventV1", ActivityID: digestText(run + "-activity-" + string(rune('a'+index))),
				RunID: run, OccurredAt: now.Format(time.RFC3339Nano), ObservedAt: now.Format(time.RFC3339Nano), AuthorityLevel: "ABCP_LEDGER",
				Category: "LIFECYCLE", Phase: "IMPLEMENTING", Status: "INFO", Title: "Step <" + run + "> & more", SourceKind: "ABCP_LEDGER",
				SourceDigest: digestText(run + "-source-" + string(rune('a'+index)))}
			if _, err := store.Append(run, registrationDigest(registrations[run]), event); err != nil {
				t.Fatal(err)
			}
		}
	}
	store.Close()
	mkdir(t, filepath.Join(f.root, "admissions"))
	mkdir(t, filepath.Join(f.root, "previews"))
	writeFile(t, filepath.Join(f.root, "admissions", "fixture.binding.json"), "{}\n")
	writeFile(t, filepath.Join(f.root, "previews", "head"), digestText("preview-head"))
	return f
}

func registrationDigest(registration runtimecatalog.RunRegistrationV1) string {
	data, _ := json.Marshal(registration)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// options are relocate's options with the manifest's SHA-256 as relocate-manifest printed it.
func (f *fixture) options() Options {
	data, _ := os.ReadFile(f.manifest)
	return Options{ServiceRoot: f.root, Manifest: f.manifest, ExpectManifestSHA256: sha256Hex(data), Command: []string{"abcp", "relocate"}}
}

func (f *fixture) writeManifest(t *testing.T) Summary {
	t.Helper()
	summary, err := WriteManifest(Options{ServiceRoot: f.root, Out: f.manifest, Command: []string{"abcp", "relocate-manifest"}})
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

// move copies the runtime folder to the same path, as rsync -aX to another host would: the same names, modes and user
// extended attributes, and every object new (new inodes).
func (f *fixture) move(t *testing.T) {
	t.Helper()
	old := f.runtime + ".old"
	if err := os.Rename(f.runtime, old); err != nil {
		t.Fatal(err)
	}
	copyTree(t, old, f.runtime)
}

func copyTree(t *testing.T, source, target string) {
	t.Helper()
	var directories []string
	err := filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		destination := filepath.Join(target, relative)
		switch {
		case info.IsDir():
			if err := os.Mkdir(destination, 0o700); err != nil {
				return err
			}
			directories = append(directories, path)
		case info.Mode().IsRegular():
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
			if err != nil {
				in.Close()
				return err
			}
			_, err = io.Copy(out, in)
			in.Close()
			if err := os.Chmod(destination, info.Mode().Perm()); err != nil {
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			return err
		default:
			return os.Symlink("copied-special", destination)
		}
		return copyXattrs(path, destination)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range directories {
		relative, _ := filepath.Rel(source, directory)
		destination := filepath.Join(target, relative)
		if err := copyXattrs(directory, destination); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Lstat(directory)
		if err := os.Chmod(destination, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	// Regular files' attributes are copied too.
	err = filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		return copyXattrs(path, filepath.Join(target, relative))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func copyXattrs(source, target string) error {
	in, err := anchor.OpenNoFollow(source)
	if err != nil {
		return err
	}
	defer in.Close()
	attributes, err := anchor.UserXattrs(int(in.Fd()))
	if err != nil {
		return err
	}
	out, err := anchor.OpenNoFollow(target)
	if err != nil {
		return err
	}
	defer out.Close()
	for name, value := range attributes {
		if err := anchor.SetFileXattr(int(out.Fd()), name, value); err != nil {
			return err
		}
	}
	return nil
}

func removeXattr(t *testing.T, path, name string) {
	t.Helper()
	pathPointer, _ := syscall.BytePtrFromString(path)
	namePointer, _ := syscall.BytePtrFromString(name)
	if _, _, errno := syscall.Syscall(syscall.SYS_LREMOVEXATTR, uintptr(unsafe.Pointer(pathPointer)), uintptr(unsafe.Pointer(namePointer)), 0); errno != 0 {
		t.Fatal(errno)
	}
}

// snapshot is every object of the runtime folder (but the relocation ledger) with its identity, mode, content and
// extended attributes, to show that a refused relocation changed nothing.
func snapshot(t *testing.T, runtime string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.Walk(runtime, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(path, "/service/"+anchor.StateDirectory) {
			return nil
		}
		stat := info.Sys().(*syscall.Stat_t)
		entry := []string{info.Mode().String(), identityOf(*stat).String()}
		file, err := anchor.OpenNoFollow(path)
		if err == nil {
			attributes, _ := anchor.UserXattrs(int(file.Fd()))
			names := make([]string, 0, len(attributes))
			for name := range attributes {
				names = append(names, name+"="+hex.EncodeToString(attributes[name]))
			}
			sort.Strings(names)
			entry = append(entry, names...)
			if info.Mode().IsRegular() {
				data, _ := io.ReadAll(file)
				entry = append(entry, digestText(string(data)))
			}
			file.Close()
		}
		result[path] = strings.Join(entry, " ")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func sameSnapshot(t *testing.T, before, after map[string]string) {
	t.Helper()
	for path, value := range before {
		if after[path] != value {
			t.Fatalf("%s changed:\n before %s\n after  %s", path, value, after[path])
		}
	}
	for path := range after {
		if _, found := before[path]; !found {
			t.Fatalf("%s appeared", path)
		}
	}
}

// opens reports whether the root opens as ABCP opens it.
func opens(root string) error { return verify(root) }
