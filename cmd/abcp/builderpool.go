package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// startBuilderPool starts the builder pool's listener (docs/plans/builder-pool-protocol.md §8). A pool file that does
// not load or check, or a wall that is not ready, logs ready=false and leaves serve running as without the file:
// builds are never stopped for the pool's sake.
func startBuilderPool(ctx context.Context, path, serviceRoot string, wall *runctl.Wall, admissions *runadmission.Controller, accountLanes []string,
	catalog *runtimecatalog.Catalog, stderr io.Writer) *builderpool.Server {
	notReady := func(reason string) *builderpool.Server {
		fmt.Fprintf(stderr, "abcp builder pool ready=false reason=%q\n", reason)
		return nil
	}
	pool, err := builderpool.Load(path, accountLanes)
	if err != nil {
		return notReady(err.Error())
	}
	if wall == nil {
		return notReady("the build wall is not ready: a builder's wall is compared with it")
	}
	ralphex := []builderproto.Binary{}
	for _, binary := range admissions.PooledRalphex(pool.File.Lanes, pool.File.OpenModels) {
		ralphex = append(ralphex, builderproto.Binary{Path: binary.Path, SHA256: binary.SHA256})
	}
	server, err := builderpool.Start(ctx, builderpool.Config{
		Pool: pool, Root: filepath.Join(serviceRoot, builderpool.FolderName), Dispatch: pool.File.Dispatch,
		Facts: func(ctx context.Context) (builderproto.Facts, error) {
			facts, err := builder.ReadFacts(ctx, wall, nil)
			facts.Ralphex = ralphex
			return facts, err
		},
		OwnerCheck: ownerCheck(catalog), Log: stderr,
	})
	if err != nil {
		return notReady(err.Error())
	}
	if pool.File.Dispatch {
		// Runs launched from now on may take a builder slot when no local one is free; with prefer_builder, a new run
		// the pool takes asks for one before a local slot.
		admissions.SetBuilderDispatchSocket(builderpool.SocketPath(serviceRoot))
		if pool.File.PreferBuilder {
			admissions.SetBuilderPreference(func(candidate runctl.BuilderCandidate) bool {
				return server.Dispatches(poolCandidate(candidate))
			})
		}
		if pool.File.AcceptOnBuilders {
			// accept_on_builders (PR 5): a run whose engine runs on a builder is accepted on it.
			admissions.SetBuilderAcceptance()
		}
	}
	return server
}

// poolCandidate is a run abcp run could dispatch as serve's lists compare it: its engine lane or its open model (PR 6),
// and whom and what it is for.
func poolCandidate(candidate runctl.BuilderCandidate) builderpool.Candidate {
	return builderpool.Candidate{Lane: candidate.Lane, Provider: candidate.Provider, Model: candidate.Model, Account: candidate.Account, Task: candidate.Task}
}

// ownerCheck proves the process pid is the one run runID's active owner lease ownerLeaseID names, by its PID, start
// and boot (§6.1): only the process that owns run X can take a builder slot for run X.
func ownerCheck(catalog *runtimecatalog.Catalog) func(string, string, int) error {
	return func(runID, ownerLeaseID string, pid int) error {
		records, err := catalog.OwnerLeases()
		if err != nil {
			// Not an answer: the catalog's lock was busy past its timeout, or a record was mid-write (§3.7, owner_unread).
			return fmt.Errorf("%w: runtime catalog: %v", builderpool.ErrOwnerUnread, err)
		}
		for _, record := range records {
			if record.RunID != runID || record.LeaseID != ownerLeaseID || record.State != runtimecatalog.OwnerLeaseActive || record.Process.PID != pid {
				continue
			}
			identity, err := recovery.CaptureProcessIdentity(pid)
			if err != nil {
				// The caller is connected, so its process is live: its /proc entry not read this time is no answer either.
				return fmt.Errorf("%w: the caller's process: %v", builderpool.ErrOwnerUnread, err)
			}
			if identity == record.Process {
				return nil
			}
		}
		return errors.New("the caller is not the run's active owner")
	}
}

func builderCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("builder", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var pins, ralphex stringList
	controller := flags.String("controller", "", "abcp serve's private address and the pool's port (10.40.0.x:18890)")
	flags.Var(&pins, "server-key-sha256", "the SHA-256 of serve's key's SubjectPublicKeyInfo (repeatable: two during a rotation)")
	credentialFile := flags.String("credential-file", builder.DefaultRuntimeDir+"/pool.credential", "the pool credential, a 0400 file root wrote at boot")
	instanceFile := flags.String("instance-file", builder.DefaultRuntimeDir+"/instance.json", "root's file of the instance's ID, private address and market")
	identityFile := flags.String("identity-file", "", "optional: the instance's signed identity document root fetched at boot (AWS's rsa2048 PKCS#7, PEM), sent in hello; one that does not read exits 3")
	wallFile := flags.String("wall-file", builder.DefaultStateDir+"/build-wall.json", "the builder's wall file, with the same bytes as df-live-1's (the boot sync's copy)")
	syncManifestFile := flags.String("sync-manifest-file", "", "the packer's manifest the boot sync extracted the synced folders and files by (default <state-dir>/manifest.json)")
	slots := flags.Int("slots", 2, "how many builds run here at once (1 to 8)")
	flags.Var(&ralphex, "ralphex", "a pooled profile's Ralphex binary (repeatable)")
	runtimeDir := flags.String("runtime-dir", builder.DefaultRuntimeDir, "tmpfs folder (0700, the builder's user) for the builds' sign-in files; anything but tmpfs is refused")
	stateDir := flags.String("state-dir", builder.DefaultStateDir, "folder (0700) for the dispatches' staging")
	stateFile := flags.String("state-file", "", "file written whole on every change for root's helper, scale-in protection while dispatches > 0 (default <runtime-dir>/state.json)")
	noticeFile := flags.String("notice-file", "", "root's helper's notice (spot_interruption, rebalance, terminating), sent to serve (default <runtime-dir>/notice.json)")
	if err := flags.Parse(args); err != nil {
		return builder.ExitUsage
	}
	if flags.NArg() != 0 || *controller == "" || len(pins) == 0 || len(ralphex) == 0 {
		fmt.Fprintln(stderr, "usage: abcp builder --controller <ip:port> --server-key-sha256 <hex> [--server-key-sha256 <hex>] --ralphex <path>... [--slots <n>] [--credential-file <file>] [--instance-file <file>] [--identity-file <file>] [--wall-file <file>] [--sync-manifest-file <file>] [--runtime-dir <folder>] [--state-dir <folder>] [--state-file <file>] [--notice-file <file>]")
		fmt.Fprintln(stderr, "exit codes: 0 stopped by a signal, 1 refused at start, 2 usage, 3 refused by serve for what a re-sync from df-live-1 fixes (abcp_mismatch, wall_mismatch, ralphex_mismatch, tools_mismatch, sync_mismatch, identity_missing, identity, protocol, version) or an --identity-file that does not read, 4 refused for what only a new image fixes (bwrap_mismatch, canaries_present)")
		return builder.ExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return builder.Run(ctx, builder.Config{
		Controller: *controller, Pins: pins, CredentialFile: *credentialFile, InstanceFile: *instanceFile, IdentityFile: *identityFile, WallFile: *wallFile,
		SyncManifestFile: *syncManifestFile, Slots: *slots, Ralphex: ralphex, RuntimeDir: *runtimeDir, StateDir: *stateDir,
		StateFile: *stateFile, NoticeFile: *noticeFile, Log: stderr,
	})
}

// startLaunchers starts what launches runs, each in its own goroutine. serve calls it once the builder pool has started
// (or is known not to), so every run it launches is given the pool's dispatch socket.
func startLaunchers(ctx context.Context, launchers ...func(context.Context)) {
	for _, launch := range launchers {
		go launch(ctx)
	}
}
