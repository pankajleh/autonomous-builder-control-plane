// Package builder is abcp builder (docs/plans/builder-pool-protocol.md §3.4, §4.3): on a builder machine, it checks
// itself, registers with abcp serve over the pool's TLS connection, sends heartbeats, and for each dispatch makes the
// run's folder from the dispatch's streams, builds and checks its own wall, and runs the engine's command with the
// same supervisor as df-live-1, streaming its output back. It never holds a run's state: abcp run on df-live-1 does.
package builder

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

// FactsTimeout bounds reading the tools' versions.
const FactsTimeout = 30 * time.Second

// ReadFacts answers this machine's facts as registration compares them (§3.4): its own abcp's SHA-256, the wall's
// facts, each Ralphex binary's digest and the tools' versions. abcp serve reads its own with the same function.
func ReadFacts(ctx context.Context, wall *runctl.Wall, ralphex []string) (builderproto.Facts, error) {
	ctx, cancel := context.WithTimeout(ctx, FactsTimeout)
	defer cancel()
	self, err := os.Executable()
	if err != nil {
		return builderproto.Facts{}, err
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	abcp, err := fileSHA256(self)
	if err != nil {
		return builderproto.Facts{}, err
	}
	facts := builderproto.Facts{AbcpSHA256: abcp, Wall: WallFacts(wall), Ralphex: []builderproto.Binary{}, Tools: ToolVersions(ctx, wall.Home())}
	for _, path := range ralphex {
		sum, err := fileSHA256(path)
		if err != nil {
			sum = "missing"
		}
		facts.Ralphex = append(facts.Ralphex, builderproto.Binary{Path: path, SHA256: sum})
	}
	return facts, nil
}

// WallFacts answers a loaded wall's facts: the file's digest, bubblewrap's digest and version, the system links.
func WallFacts(wall *runctl.Wall) builderproto.WallFacts {
	return builderproto.WallFacts{FileSHA256: wall.SHA256(), BwrapSHA256: wall.BwrapSHA256(), BwrapVersion: wall.Version(), Links: wall.Links()}
}

// ToolVersions answers the tools a build's PATH names (§3.4): every Node folder under ~/.nvm/versions/node, Claude
// Code's, Codex's and Git's versions, pnpm's store versions and the Playwright browser folders.
func ToolVersions(ctx context.Context, home string) []builderproto.Tool {
	tools := []builderproto.Tool{}
	folders := func(name, folder string) {
		entries, err := os.ReadDir(folder)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
				tools = append(tools, builderproto.Tool{Name: name, Version: entry.Name()})
			}
		}
	}
	folders("node", filepath.Join(home, ".nvm", "versions", "node"))
	for _, name := range []string{"claude", "codex", "git"} {
		tools = append(tools, builderproto.Tool{Name: name, Version: commandVersion(ctx, name)})
	}
	folders("pnpm-store", filepath.Join(home, ".local", "share", "pnpm", "store"))
	folders("playwright", filepath.Join(home, ".cache", "ms-playwright"))
	sort.Slice(tools, func(i, j int) bool {
		if tools[i].Name != tools[j].Name {
			return tools[i].Name < tools[j].Name
		}
		return tools[i].Version < tools[j].Version
	})
	return tools
}

func commandVersion(ctx context.Context, name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return "missing"
	}
	command := exec.CommandContext(ctx, path, "--version")
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	var output bytes.Buffer
	command.Stdout = &output
	if err := command.Run(); err != nil {
		return "failed"
	}
	line, _ := bufio.NewReader(&output).ReadString('\n')
	line = strings.TrimSpace(line)
	if len(line) > 128 {
		line = line[:128]
	}
	return line
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, 1<<30)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
