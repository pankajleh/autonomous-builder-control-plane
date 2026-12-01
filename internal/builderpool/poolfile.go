// Package builderpool is abcp serve's side of the builder pool (docs/plans/builder-pool-protocol.md): the pool file,
// the TLS listener builders register on, the registry and its heartbeats, builder slot leases with epochs, and the
// local socket abcp run reserves a slot on and serve relays its dispatch through. abcp run's client of that socket is
// here too (client.go). Without --builder-pool-file none of it runs.
package builderpool

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

const (
	// MaxPoolFileBytes bounds the pool file.
	MaxPoolFileBytes = 64 << 10
	// MaxBuilders bounds max_builders; MaxSlotsPerBuilder a builder's slots.
	MaxBuilders        = 200
	MaxSlotsPerBuilder = 8
	maxAllowedPeers    = 16
	maxKeyFileBytes    = 4 << 10
)

// PoolFileV1 is the protected file `abcp serve --builder-pool-file` names (0600, the controller's user, strict JSON).
type PoolFileV1 struct {
	SchemaVersion int `json:"schema_version"`
	// Listen is the private (RFC 1918) or loopback address and port builders connect to; never a wildcard or a public
	// address. Loopback is for tests: there, peers on loopback are accepted.
	Listen string `json:"listen"`
	// AllowedPeers are the builders' subnets. A peer outside them, or at one of serve's own addresses (a build on
	// df-live-1 shares its network), is closed before TLS.
	AllowedPeers []string `json:"allowed_peers"`
	// TLSKeyFile is serve's Ed25519 key (PKCS#8 PEM, 0600): abcp-config/builder-pool/server.key. Builders pin it.
	TLSKeyFile string `json:"tls_key_file"`
	// CredentialFiles are the pool credential's copies (one, or two during a rotation), each read like the bearer token.
	CredentialFiles []string `json:"credential_files"`
	// SyncManifestFile is the packer's manifest on df-live-1 (builderproto.DefaultSyncManifestFile when not given):
	// each synced folder's fingerprint and each packed file's digest, read at each registration. Without it no builder
	// registers.
	SyncManifestFile string `json:"sync_manifest_file,omitempty"`
	MaxBuilders      int    `json:"max_builders"`
	SlotsPerBuilder  int    `json:"slots_per_builder"`
	// Lanes are the API-key engine lanes whose builds may go to a builder; never an account lane.
	Lanes []string `json:"lanes"`
	// OpenModels are the open-model engines whose builds may go to a builder (PR 6), each "<provider id>/<model name>"
	// as a manifest names them (deepseek/deepseek-flash), each once. A build on one keeps its key read, its model's slot,
	// its preflight and its fallback on df-live-1; only its relay and its Codex home move to the builder. Empty (the
	// default), no open-model build goes to a builder.
	OpenModels []string `json:"open_models,omitempty"`
	// Dispatch sends builds to builders (builder pool PR 3: their branch, progress and session logs come back).
	Dispatch bool `json:"dispatch"`
	// DispatchTasks and DispatchAccounts limit dispatch. With both absent or empty, any dispatchable run may go to a
	// builder; otherwise only a run whose admission's product task ID is in DispatchTasks (as the admission plan's
	// "Product task ID" line records it: Repo C's task, the live rollout's first limit, QA's own task), or whose
	// delegated actor's subject ID is in DispatchAccounts (the plan's "Delegated actor" line). Repo C submits every
	// customer build as its operator (operator-p1), so the delegated actor never names the person: DispatchAccounts
	// serves direct admissions (a proof's own actor), and a development run, which has no product task, matches
	// through it only.
	DispatchTasks    []string `json:"dispatch_tasks,omitempty"`
	DispatchAccounts []string `json:"dispatch_accounts,omitempty"`
	// PreferBuilder (only with dispatch) makes a new run the pool takes ask for a builder slot before a local one, in
	// the same 250 ms loop: with no builder slot free it takes a local slot as before, never waiting longer. Every
	// other run stays local first. For the go-live, so a listed proof build reaches a builder although df-live-1's local
	// slots are free.
	PreferBuilder bool `json:"prefer_builder,omitempty"`
	// AcceptOnBuilders (only with dispatch, builder pool PR 5) runs the branch acceptance of a run whose engine's command
	// ran on a builder on that same builder, in a checkout and a wall of its own, the builder's slot held through it:
	// serve gives the runs it launches --builder-accept. A run whose engine ran on df-live-1 keeps its acceptance there.
	// Off (the default), every acceptance runs on df-live-1 as before.
	AcceptOnBuilders bool `json:"accept_on_builders,omitempty"`
	// BringBackBudgetBytes bounds what one dispatch may bring back to df-live-1, bundles and mirrored files together
	// (builderproto.DefaultBringBackBudgetBytes, 8 GiB, when not given; 64 MiB to 64 GiB).
	BringBackBudgetBytes int64 `json:"bring_back_budget_bytes,omitempty"`
	// Identity, when given, makes every hello carry its instance's signed identity document, checked with the
	// certificate it pins and its account and region (§14). Without it a document, if sent, is not read.
	Identity *IdentityV1 `json:"identity,omitempty"`
}

// MaxDispatchAccounts bounds dispatch_accounts, MaxDispatchTasks dispatch_tasks, MaxOpenModels open_models.
const (
	MaxDispatchAccounts = 64
	MaxDispatchTasks    = 64
	MaxOpenModels       = 64
)

// pooled reports whether the pool file takes a run of this engine lane, or of this open-model provider and model (its
// lane then empty), before its lists of tasks and accounts are asked.
func (f PoolFileV1) pooled(lane, provider, model string) bool {
	if provider != "" || model != "" {
		if lane != "" {
			return false
		}
		for _, listed := range f.OpenModels {
			if listed == provider+"/"+model {
				return true
			}
		}
		return false
	}
	for _, pooledLane := range f.Lanes {
		if pooledLane == lane {
			return true
		}
	}
	return false
}

// dispatchRefused answers why the pool file keeps a run of this delegated actor and product task off builders ("" when
// it does not): ReasonTask when it limits by tasks and the run has one or it limits by tasks only, else ReasonAccount.
func (f PoolFileV1) dispatchRefused(account, task string) string {
	if len(f.DispatchTasks) == 0 && len(f.DispatchAccounts) == 0 {
		return ""
	}
	for _, listed := range f.DispatchTasks {
		if task != "" && listed == task {
			return ""
		}
	}
	for _, listed := range f.DispatchAccounts {
		if account != "" && listed == account {
			return ""
		}
	}
	if len(f.DispatchTasks) > 0 && (task != "" || len(f.DispatchAccounts) == 0) {
		return ReasonTask
	}
	return ReasonAccount
}

// Pool is a loaded, checked pool file with its key and credentials.
type Pool struct {
	// File is the pool file as it loaded.
	File        PoolFileV1
	Key         ed25519.PrivateKey
	KeySHA256   string
	Credentials [][]byte
	Peers       builderproto.PeerCheck
	// Identity is the pool file's identity block, loaded; nil without one.
	Identity *IdentityCheck
}

// Load reads and checks the pool file, its key and its credentials. accountLanes are refused in lanes.
func Load(path string, accountLanes []string) (Pool, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return Pool{}, errors.New("the pool file path must be absolute and clean")
	}
	data, err := enginelane.ReadPrivate(path, MaxPoolFileBytes)
	if err != nil {
		return Pool{}, fmt.Errorf("pool file: %v", err)
	}
	var file PoolFileV1
	if err := strictjson.Decode(data, &file); err != nil {
		return Pool{}, errors.New("pool file does not decode")
	}
	if file.SchemaVersion != 1 {
		return Pool{}, errors.New("pool file schema_version must be 1")
	}
	if len(file.DispatchAccounts) > MaxDispatchAccounts {
		return Pool{}, fmt.Errorf("dispatch_accounts must name at most %d accounts", MaxDispatchAccounts)
	}
	accounts := map[string]bool{}
	for _, account := range file.DispatchAccounts {
		if serviceapi.ValidatePrincipalID(account) != nil || accounts[account] {
			return Pool{}, errors.New("dispatch_accounts must name each account once, as an admission's delegated actor names it")
		}
		accounts[account] = true
	}
	if file.BringBackBudgetBytes == 0 {
		file.BringBackBudgetBytes = builderproto.DefaultBringBackBudgetBytes
	}
	if file.BringBackBudgetBytes < 64<<20 || file.BringBackBudgetBytes > 64<<30 {
		return Pool{}, errors.New("bring_back_budget_bytes must be between 64 MiB and 64 GiB")
	}
	if file.PreferBuilder && !file.Dispatch {
		return Pool{}, errors.New("prefer_builder is only for a pool file with \"dispatch\": true")
	}
	if file.AcceptOnBuilders && !file.Dispatch {
		return Pool{}, errors.New("accept_on_builders is only for a pool file with \"dispatch\": true")
	}
	if len(file.DispatchTasks) > MaxDispatchTasks {
		return Pool{}, fmt.Errorf("dispatch_tasks must name at most %d tasks", MaxDispatchTasks)
	}
	tasks := map[string]bool{}
	for _, task := range file.DispatchTasks {
		if !authority.CanonicalUUID(task) || tasks[task] {
			return Pool{}, errors.New("dispatch_tasks must name each product task once, as a lowercase UUID")
		}
		tasks[task] = true
	}
	if err := checkListen(file.Listen); err != nil {
		return Pool{}, err
	}
	if len(file.AllowedPeers) == 0 || len(file.AllowedPeers) > maxAllowedPeers {
		return Pool{}, fmt.Errorf("allowed_peers must name 1 to %d subnets", maxAllowedPeers)
	}
	peers, err := builderproto.AllowedPeers(file.AllowedPeers)
	if err != nil {
		return Pool{}, err
	}
	if file.MaxBuilders < 1 || file.MaxBuilders > MaxBuilders {
		return Pool{}, fmt.Errorf("max_builders must be between 1 and %d", MaxBuilders)
	}
	if file.SlotsPerBuilder < 1 || file.SlotsPerBuilder > MaxSlotsPerBuilder {
		return Pool{}, fmt.Errorf("slots_per_builder must be between 1 and %d", MaxSlotsPerBuilder)
	}
	if file.SyncManifestFile == "" {
		file.SyncManifestFile = builderproto.DefaultSyncManifestFile
	}
	if !filepath.IsAbs(file.SyncManifestFile) || filepath.Clean(file.SyncManifestFile) != file.SyncManifestFile {
		return Pool{}, errors.New("sync_manifest_file must be an absolute clean path")
	}
	if len(file.Lanes) == 0 {
		return Pool{}, errors.New("lanes must name the API-key engine lanes builds may go to builders on")
	}
	account := map[string]bool{}
	for _, lane := range accountLanes {
		account[lane] = true
	}
	seen := map[string]bool{}
	for _, lane := range file.Lanes {
		if !enginelane.ValidName(lane) || seen[lane] || account[lane] {
			return Pool{}, fmt.Errorf("lane %q is not an API-key engine lane named once", lane)
		}
		seen[lane] = true
	}
	if len(file.OpenModels) > MaxOpenModels {
		return Pool{}, fmt.Errorf("open_models must name at most %d models", MaxOpenModels)
	}
	openModels := map[string]bool{}
	for _, pair := range file.OpenModels {
		provider, model, ok := strings.Cut(pair, "/")
		if !ok || !openmodel.ValidProviderID(provider) || !openmodel.ValidModelName(model) || openModels[pair] {
			return Pool{}, fmt.Errorf("open_models must name each open model once, as <provider id>/<model name>: %q", pair)
		}
		openModels[pair] = true
	}
	if !filepath.IsAbs(file.TLSKeyFile) || filepath.Clean(file.TLSKeyFile) != file.TLSKeyFile {
		return Pool{}, errors.New("tls_key_file must be an absolute clean path")
	}
	keyData, err := enginelane.ReadPrivate(file.TLSKeyFile, maxKeyFileBytes)
	if err != nil {
		return Pool{}, fmt.Errorf("tls_key_file: %v", err)
	}
	key, err := builderproto.ParseServerKey(keyData)
	if err != nil {
		return Pool{}, err
	}
	pin, err := builderproto.KeySHA256(key.Public())
	if err != nil {
		return Pool{}, err
	}
	if len(file.CredentialFiles) < 1 || len(file.CredentialFiles) > 2 {
		return Pool{}, errors.New("credential_files must name one or two files")
	}
	pool := Pool{File: file, Key: key, KeySHA256: pin, Peers: peers}
	if file.Identity != nil {
		if pool.Identity, err = loadIdentity(*file.Identity); err != nil {
			return Pool{}, err
		}
	}
	for _, credentialFile := range file.CredentialFiles {
		credential, err := serviceapi.ReadProtectedToken(credentialFile)
		if err != nil {
			// Never the value: only that the file did not read.
			return Pool{}, errors.New("a pool credential file does not read as a protected token of 32 to 512 bytes")
		}
		pool.Credentials = append(pool.Credentials, []byte(credential))
	}
	return pool, nil
}

func checkListen(listen string) error {
	address, err := netip.ParseAddrPort(listen)
	if err != nil || address.Port() == 0 {
		return errors.New("listen must be an IP address and a port")
	}
	ip := address.Addr()
	if ip.IsUnspecified() || !(ip.IsPrivate() || ip.IsLoopback()) || !ip.Is4() && !ip.Is6() {
		return errors.New("listen must be a private (RFC 1918) or loopback address, never a wildcard or a public one")
	}
	return nil
}

// interfaceAddrs reads this host's addresses; tests replace it. ownAddressesEvery is how long a reading is kept.
var (
	interfaceAddrs    = net.InterfaceAddrs
	ownAddressesEvery = 30 * time.Second
)

// ownAddresses answers this host's addresses, so a peer at one of them (a build on df-live-1) is refused. A listener
// on loopback, which only this host reaches, keeps loopback peers: that is how tests run.
func ownAddresses(listen string) (map[netip.Addr]bool, error) {
	own := map[netip.Addr]bool{}
	addresses, err := interfaceAddrs()
	if err != nil {
		return nil, err
	}
	loopbackListen := false
	if address, err := netip.ParseAddrPort(listen); err == nil {
		loopbackListen = address.Addr().IsLoopback()
	}
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr().Unmap()
		if loopbackListen && ip.IsLoopback() {
			continue
		}
		own[ip] = true
	}
	if !loopbackListen {
		own[netip.MustParseAddr("127.0.0.1")], own[netip.IPv6Loopback()] = true, true
	}
	return own, nil
}

// PeerCheck answers the listener's check: in allowed_peers, and not at one of serve's own addresses. The host's
// addresses are read again once a reading is older than ownAddressesEvery (30 s), so an address it gains later is
// refused too; a reading that fails keeps the last one.
func (p Pool) PeerCheck() (builderproto.PeerCheck, error) {
	own, err := ownAddresses(p.File.Listen)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	read := time.Now()
	return func(ip net.IP) bool {
		address, ok := netip.AddrFromSlice(ip)
		if !ok {
			return false
		}
		address = address.Unmap()
		mu.Lock()
		if time.Since(read) >= ownAddressesEvery {
			if again, err := ownAddresses(p.File.Listen); err == nil {
				own = again
			}
			read = time.Now()
		}
		mine := own[address]
		mu.Unlock()
		if mine {
			return false
		}
		if !p.File.loopbackListen() && address.IsLoopback() {
			return false
		}
		return p.Peers(ip)
	}, nil
}

func (f PoolFileV1) loopbackListen() bool {
	address, err := netip.ParseAddrPort(f.Listen)
	return err == nil && address.Addr().IsLoopback()
}
