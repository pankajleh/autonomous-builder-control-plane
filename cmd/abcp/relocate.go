package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/relocation"
)

// relocateManifestCommand records a service root where its anchors were written, with its ABCP stopped
// (docs/plans/relocate-service-root.md). It writes only --out.
func relocateManifestCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("relocate-manifest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("service-root", "", "canonical service root, with its ABCP stopped")
	out := flags.String("out", "", "manifest file to create (0600); it must not exist and not be inside the root")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *root == "" || *out == "" {
		fmt.Fprintln(stderr, "usage: abcp relocate-manifest --service-root <root> --out <file>")
		return 2
	}
	summary, err := relocation.WriteManifest(relocation.Options{ServiceRoot: *root, Out: *out,
		Command: append([]string{"abcp", "relocate-manifest"}, args...)})
	if err != nil {
		fmt.Fprintf(stderr, "abcp relocate-manifest: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "abcp relocate-manifest root=%s root_identity=%s namespaces=%d objects=%d bytes=%d anchors=%d provider_proofs=%d manifest_sha256=%s\n",
		summary.ServiceRoot, summary.OldRoot, summary.Namespaces, summary.Objects, summary.Bytes, summary.Anchors, summary.ProviderProofs, summary.ManifestSHA256)
	return 0
}

// relocateCommand checks a service root copied to this disk against its manifest and rewrites every anchor for the
// objects' new devices and inodes, all or nothing (docs/plans/relocate-service-root.md). Exit 3: nothing to relocate.
func relocateCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("relocate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("service-root", "", "canonical service root, copied here at the same path, with no ABCP running on it")
	manifest := flags.String("manifest", "", "the manifest relocate-manifest wrote where the root's anchors were written")
	expect := flags.String("expect-manifest-sha256", "", "the manifest's SHA-256 as relocate-manifest printed it, carried apart from the manifest")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *root == "" || *manifest == "" || *expect == "" {
		fmt.Fprintln(stderr, "usage: abcp relocate --service-root <root> --manifest <file> --expect-manifest-sha256 <sha256>")
		return 2
	}
	summary, err := relocation.Relocate(relocation.Options{ServiceRoot: *root, Manifest: *manifest, ExpectManifestSHA256: *expect,
		Command: append([]string{"abcp", "relocate"}, args...)})
	if summary.Recovered != "" {
		fmt.Fprintf(stderr, "abcp relocate: %s\n", summary.Recovered)
	}
	switch {
	case errors.Is(err, relocation.ErrNothingToRelocate):
		fmt.Fprintf(stderr, "abcp relocate: %v (device %d inode %d)\n", err, summary.NewRoot.Device, summary.NewRoot.Inode)
		return 3
	case err != nil:
		fmt.Fprintf(stderr, "abcp relocate: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "abcp relocate root=%s manifest_sha256=%s old_root=%s new_root=%s objects=%d files=%d xattrs=%d provider_proofs=%d record=%d\n",
		summary.ServiceRoot, summary.ManifestSHA256, summary.OldRoot, summary.NewRoot, summary.Objects, summary.Files, summary.Attributes, summary.ProviderProofs, summary.Sequence)
	return 0
}

// providerProofSheetCommand records the provider proofs of a service root where they were written, with its ABCP stopped:
// what relocate-manifest lists of them, for relocate-provider-proofs on a root relocated before relocate-manifest listed
// them (docs/plans/relocate-provider-proofs.md). It writes only --out.
func providerProofSheetCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("provider-proof-sheet", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("service-root", "", "canonical service root the root was moved from, with its ABCP stopped")
	out := flags.String("out", "", "sheet file to create (0600); it must not exist and not be inside the root")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *root == "" || *out == "" {
		fmt.Fprintln(stderr, "usage: abcp provider-proof-sheet --service-root <root> --out <file>")
		return 2
	}
	summary, err := relocation.WriteProofSheet(relocation.Options{ServiceRoot: *root, Out: *out,
		Command: append([]string{"abcp", "provider-proof-sheet"}, args...)})
	if err != nil {
		fmt.Fprintf(stderr, "abcp provider-proof-sheet: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "abcp provider-proof-sheet root=%s root_identity=%s provider_proofs=%d sheet_sha256=%s\n",
		summary.ServiceRoot, summary.OldRoot, summary.ProviderProofs, summary.SheetSHA256)
	return 0
}

// relocateProviderProofsCommand translates, with that sheet, the provider proofs of a service root relocated here before
// relocate-manifest listed them, as relocate now does, under relocate's locks, gate, check and record. Exit 3: nothing to
// translate.
func relocateProviderProofsCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("relocate-provider-proofs", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("service-root", "", "canonical service root relocated here, with no ABCP running on it")
	sheet := flags.String("sheet", "", "the sheet provider-proof-sheet wrote where the root was moved from")
	expect := flags.String("expect-sheet-sha256", "", "the sheet's SHA-256 as provider-proof-sheet printed it, carried apart from the sheet")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *root == "" || *sheet == "" || *expect == "" {
		fmt.Fprintln(stderr, "usage: abcp relocate-provider-proofs --service-root <root> --sheet <file> --expect-sheet-sha256 <sha256>")
		return 2
	}
	summary, err := relocation.RelocateProviderProofs(relocation.Options{ServiceRoot: *root, Sheet: *sheet, ExpectSheetSHA256: *expect,
		Command: append([]string{"abcp", "relocate-provider-proofs"}, args...)})
	if summary.Recovered != "" {
		fmt.Fprintf(stderr, "abcp relocate-provider-proofs: %s\n", summary.Recovered)
	}
	switch {
	case errors.Is(err, relocation.ErrNothingToTranslate):
		fmt.Fprintf(stderr, "abcp relocate-provider-proofs: %v (listed=%d held=%d not_here=%d)\n", err, summary.ProviderProofs, summary.Held, summary.NotHere)
		return 3
	case err != nil:
		fmt.Fprintf(stderr, "abcp relocate-provider-proofs: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "abcp relocate-provider-proofs root=%s sheet_sha256=%s listed=%d held=%d translated=%d not_here=%d files=%d record=%d\n",
		summary.ServiceRoot, summary.SheetSHA256, summary.ProviderProofs, summary.Held, summary.Translated, summary.NotHere, summary.Files, summary.Sequence)
	return 0
}

// refusedUnfinished prints why command does not open a service root whose relocation folder records a relocation or a
// translation of provider proofs in progress, or cannot be read, and reports whether it refused
// (docs/plans/relocate-provider-proofs.md). The unfinished one is finished by its own command before ABCP writes anything
// to the root; a gated one is refused by every open as well.
func refusedUnfinished(stderr io.Writer, command, root string) bool {
	if err := relocation.Unfinished(root); err != nil {
		fmt.Fprintf(stderr, "abcp %s: %v\n", command, err)
		return true
	}
	return false
}
