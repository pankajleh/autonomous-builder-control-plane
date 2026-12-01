package builder

// An open-model dispatch (builder pool PR 6, docs/plans/builder-pool-protocol.md §16): a build on an open-model provider
// (executor.provider, such as DeepSeek through Codex) whose key, model slot, preflight, fallback and evidence stay on
// df-live-1. Only its relay and its Codex home move here:
//
//   - the relay runs in this process, beside the wall and never inside it, on this machine's own 127.0.0.1 under a path
//     token of its own; the wall shares the host's network, so the build's Codex reaches it, and a request without the
//     token (another slot's build on the same loopback) is refused;
//   - the engine home's config.toml and the model's catalog are written here, by the same code as on df-live-1, naming
//     this relay: the bytes df-live-1 wrote but for the relay's address, which the dispatch's digests prove;
//   - the relay's log is kept in the dispatch's staging, capped (MaxRelayLogBytes: past it lines are dropped and
//     counted, never moved aside), and comes back with the bring-back as appends of kind relay;
//   - the key arrives only in the start frame's environment, as the provider's <ID>_API_KEY, kept in memory: never on
//     this machine's disk, never logged. The relay never reads or adds it: Codex's own Authorization header goes on.
//
// The relay is closed once the engine can never run again: at release, on a stale lease, on a move, and when the
// acceptance takes the lease. R3's attempt on the same dispatch keeps it.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

// openModelHome is what this builder made for an open-model dispatch: its relay and its log, and what prepared answers.
type openModelHome struct {
	relay     *openmodel.Relay
	log       *openmodel.CappedLog
	made      builderproto.PreparedOpenModel
	closeOnce sync.Once
}

// validateOpenModel checks an open-model dispatch's engine: the provider's public settings as a manifest's are checked,
// the model one of its models, the digests of what df-live-1 wrote, no sign-in (no auth.json: the key goes in the start
// frame's environment only), and Codex's session folder.
func validateOpenModel(spec *builderproto.Dispatch) error {
	open := spec.OpenModel
	provider := open.Provider.Provider()
	if err := provider.ValidatePublic(); err != nil {
		return fmt.Errorf("the dispatch's open model: %w", err)
	}
	model, ok := provider.Model(open.Model)
	if !ok {
		return fmt.Errorf("the dispatch's open model %q is not one of its provider's", open.Model)
	}
	if !builderproto.ValidDigest(open.ConfigSHA256) || (open.CatalogSHA256 != "") != (model.CodexCatalog != nil) ||
		open.CatalogSHA256 != "" && !builderproto.ValidDigest(open.CatalogSHA256) {
		return errors.New("the dispatch's open model: its config.toml's or its catalog's digest")
	}
	if spec.SignIn != nil {
		return errors.New("an open-model dispatch carries no sign-in: its key comes in the start frame's environment alone")
	}
	sessions := 0
	for _, folder := range spec.Folders {
		if folder.Role == builderproto.RoleSessions {
			sessions++
			if folder.Target != filepath.Join(spec.RunFolder, "engine-home", "sessions") {
				return errors.New("an open-model dispatch's session folder is Codex's")
			}
		}
	}
	if sessions != 1 {
		return errors.New("an open-model dispatch names Codex's session folder once")
	}
	return nil
}

// startOpenModel starts the dispatch's relay (when its provider asks for one) and stages the engine home's files that
// name it, before the run's folder is made: answered as engine settings files for MakeFolder to write, new, in the
// engine home. The dispatch's digests must be what this builder makes with the provider's own base_url, as df-live-1
// wrote it: the same code makes the same bytes, or the dispatch is refused.
func (d *dispatch) startOpenModel() ([]builderproto.FileSpec, map[string]string, error) {
	open := d.spec.OpenModel
	provider := open.Provider.Provider()
	model, _ := provider.Model(open.Model)
	engineHome := filepath.Join(d.spec.RunFolder, "engine-home")
	config, catalog := homeDigests(openmodel.CodexHomeFiles(provider, model, engineHome, provider.BaseURL))
	if config != open.ConfigSHA256 || catalog != open.CatalogSHA256 {
		return nil, nil, errors.New("the dispatch's Codex home is not the one this builder makes for its open model (another abcp?)")
	}
	home := &openModelHome{}
	baseURL := provider.BaseURL
	if provider.Relay {
		dir := filepath.Join(d.staging, "relay")
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, nil, err
		}
		log, err := openmodel.OpenCappedLog(filepath.Join(dir, builderproto.RelayLogName), builderproto.MaxRelayLogBytes)
		if err != nil {
			return nil, nil, err
		}
		relay, err := openmodel.StartRelay(provider, model, openmodel.RelayOptions{Log: log, Run: d.spec.RunID})
		if err != nil {
			log.Close()
			return nil, nil, err
		}
		home.relay, home.log, home.made.RelayAddress = relay, log, relay.Address()
		baseURL = relay.URL()
	}
	d.mu.Lock()
	d.openModel = home
	d.mu.Unlock()
	files := openmodel.CodexHomeFiles(provider, model, engineHome, baseURL)
	home.made.ConfigSHA256, home.made.CatalogSHA256 = homeDigests(files)
	dir := filepath.Join(d.staging, "open-model")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, nil, err
	}
	specs, paths := []builderproto.FileSpec{}, map[string]string{}
	for _, file := range files {
		path := filepath.Join(dir, file.Name)
		if err := writeNew(path, file.Data); err != nil {
			return nil, nil, err
		}
		sum := sha256.Sum256(file.Data)
		id := "open-model-" + strings.TrimSuffix(file.Name, filepath.Ext(file.Name))
		specs = append(specs, builderproto.FileSpec{ID: id, Role: builderproto.RoleEngineSettings, Target: filepath.Join(engineHome, file.Name),
			Size: int64(len(file.Data)), SHA256: hex.EncodeToString(sum[:])})
		paths[id] = path
	}
	d.s.logf("abcp builder dispatch %s open model %s/%s relay=%t", shortID(d.ref.DispatchID), provider.ID, model.Name, provider.Relay)
	return specs, paths, nil
}

// homeDigests answers the SHA-256 of a Codex home's config.toml and of its catalog ("" without one).
func homeDigests(files []openmodel.HomeFile) (config, catalog string) {
	for _, file := range files {
		sum := sha256.Sum256(file.Data)
		switch file.Name {
		case "config.toml":
			config = hex.EncodeToString(sum[:])
		case openmodel.CatalogFile:
			catalog = hex.EncodeToString(sum[:])
		}
	}
	return config, catalog
}

// preparedOpenModel answers what prepared says of the dispatch's open model, nil for any other dispatch.
func (d *dispatch) preparedOpenModel() *builderproto.PreparedOpenModel {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.openModel == nil {
		return nil
	}
	made := d.openModel.made
	return &made
}

// relayQuietFor bounds how long a builder waits, once the engine has ended, for its relay's requests to end and be
// logged: Codex is gone, so each ends at once.
const relayQuietFor = 5 * time.Second

// relayQuiet waits for the dispatch's relay to serve no request, so the last one's line is in its log before the last
// bring-back pass reads it.
func (d *dispatch) relayQuiet() {
	d.mu.Lock()
	home := d.openModel
	d.mu.Unlock()
	if home != nil && home.relay != nil && !home.relay.Quiet(relayQuietFor) {
		d.s.logf("abcp builder dispatch %s relay still serving a request %s after the engine ended", shortID(d.ref.DispatchID), relayQuietFor)
	}
}

// closeRelay stops the dispatch's relay and closes its log, once the engine can never run again; the lines it dropped
// past its cap are logged then, once.
func (d *dispatch) closeRelay() {
	d.mu.Lock()
	home := d.openModel
	d.mu.Unlock()
	if home == nil {
		return
	}
	home.closeOnce.Do(func() {
		var err error
		if home.relay != nil {
			err = home.relay.Close()
		}
		if home.log != nil {
			err = errors.Join(err, home.log.Close())
			if dropped := home.log.Dropped(); dropped > 0 {
				d.s.logf("abcp builder dispatch %s relay log capped at %d bytes: %d lines dropped", shortID(d.ref.DispatchID), builderproto.MaxRelayLogBytes, dropped)
			}
		}
		if err != nil {
			d.s.logf("abcp builder dispatch %s relay not closed whole: %v", shortID(d.ref.DispatchID), err)
		}
	})
}

// checkOpenModelStart requires an open-model command's environment to carry its provider's key once, as
// <ID>_API_KEY, and no OpenAI key beside it; no value is ever named.
func (d *dispatch) checkOpenModelStart(env []string) error {
	open := d.spec.OpenModel
	if open == nil {
		return nil
	}
	name := open.Provider.Provider().EnvKey()
	found := 0
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case name:
			if value == "" {
				return fmt.Errorf("the provider's key %s is empty in the command's environment", name)
			}
			found++
		case "OPENAI_API_KEY":
			return errors.New("an open-model command's environment carries OPENAI_API_KEY beside its provider's key")
		}
	}
	if found != 1 {
		return fmt.Errorf("the provider's key %s is not in the command's environment once", name)
	}
	return nil
}
