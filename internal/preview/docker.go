package preview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/pgcount"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

type dockerCommand func(context.Context, ...string) (string, error)
type presentation struct {
	server    *http.Server
	transport *http.Transport
	// slow carries an app's own AI conversation requests (aiConversationPath), dialling through transport.
	slow                  *http.Transport
	url, endpoint, handle string
	appCookies            bool
	appAuthorization      bool
	// volume is the hosted data volume mounted at /data in the data service, or "" for a preview.
	volume string
	// pages is the folder of page files mounted read-only at /pages in the profile's pages service, or "" for none.
	pages string
	// gateway is the host's own address on the group's network, which no service may reach (see previewSubnets).
	gateway netip.Addr
	// egress is the group's filtering proxy on the gateway, for a profile with Egress (egress.go), or nil.
	egress *egressProxy
	closed atomic.Bool
	// stopOutput ends the attached server of a hosted app (BF-07c2), and outputDone is closed once it has ended; both
	// are nil for every other group.
	stopOutput context.CancelFunc
	outputDone chan struct{}
}

// An app's own AI conversation waits for its model (Repo C's APP_AI.md, and its gateway's slowRequest): a POST to
// /api/ai/(public/)conversations, a conversation's messages or its hand-over may answer later than a page's 5 s, so its
// answer is awaited for aiResponseWait, under the presentation server's 30 s write deadline. Every other request keeps
// 5 s. On 2026-10-30 a support app's answer after 5.6 s reached its visitor as this proxy's 503.
var aiConversationPath = regexp.MustCompile(`^/api/ai/(?:public/)?conversations(?:/[0-9]{1,12}/(?:messages|handover))?$`)

const aiResponseWait = 29 * time.Second

// presentedTransport sends an app's AI conversation requests by slow and every other request by page.
type presentedTransport struct{ page, slow http.RoundTripper }

func (t presentedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && aiConversationPath.MatchString(r.URL.Path) {
		return t.slow.RoundTrip(r)
	}
	return t.page.RoundTrip(r)
}

// Preview networks live only in previewSubnets. The host's own rule (the owner's abcp-preview-isolation unit, board #93,
// 2026-09-30) drops new connections from this range to the host, so a service reaches neither the internet (its network
// is internal) nor the host through its network's gateway. The probe proves both before a profile is approved. Each
// group network is one /28 of the range, 4096 of them.
var previewSubnets = netip.MustParsePrefix("10.213.0.0/16")

const previewSubnetBits = 28

// previewSubnet is a group's attempt-th candidate /28, counting on from a place given by its id.
func previewSubnet(id string, attempt int) netip.Prefix {
	start, _ := strconv.ParseUint(id[:4], 16, 32)
	index := (int(start) + attempt) % (1 << (previewSubnetBits - previewSubnets.Bits()))
	base := previewSubnets.Addr().As4()
	base[2], base[3] = byte(index>>4), byte(index&15)<<4
	return netip.PrefixFrom(netip.AddrFrom4(base), previewSubnetBits)
}

// inPreviewSubnets reports an IPv4 address inside the preview range.
func inPreviewSubnets(address string) bool {
	ip, err := netip.ParseAddr(address)
	return err == nil && ip.Is4() && previewSubnets.Contains(ip)
}

// gatewayCookie reports a cookie name the preview gateway keeps for itself; such cookies never reach or come from an app.
func gatewayCookie(name string) bool {
	return strings.HasPrefix(name, "__Host-preview") || strings.HasPrefix(name, "__Host-unlock")
}

// appCookieHeader is a Cookie header without the gateway's own cookies, or "" when nothing is left.
func appCookieHeader(values []string) string {
	kept := []string{}
	for _, value := range values {
		for _, part := range strings.Split(value, ";") {
			part = strings.TrimSpace(part)
			name, _, ok := strings.Cut(part, "=")
			if ok && name != "" && !gatewayCookie(strings.TrimSpace(name)) {
				kept = append(kept, part)
			}
		}
	}
	return strings.Join(kept, "; ")
}

type dockerRuntime struct {
	mu              sync.Mutex
	root, namespace string
	run             dockerCommand
	approved        map[string]bool
	groups          map[string]*presentation
	// stream runs one Docker command with the given standard input and output, for hosted backups and restores.
	stream func(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error
	// attach runs one Docker command for as long as it lasts, its output and errors both to w, and answers its exit
	// code: a hosted app's own server (BF-07c2). Without it, that server starts detached like every other.
	attach func(ctx context.Context, w io.Writer, args ...string) (int, error)
	// listen opens the probe's listener on a group network's gateway, to prove that no service reaches the host.
	listen func(network, address string) (net.Listener, error)
	// relay is where a preview's relay requests go (BF-08b), or nil: a profile naming EgressAutobuildRelay is then
	// unavailable rather than handing its app an address that answers nothing.
	relay *AppRelay
	// proofLog gets one line per profile whose proof failed, or nothing when nil (WithProofLog).
	proofLog io.Writer
}

// hostedSleepSeconds keeps a hosted instance's containers alive until they are stopped: ten years.
const hostedSleepSeconds = 10 * 365 * 24 * 3600

// dockerEnvironment ignores ambient Docker contexts, endpoints, registry credentials and proxy settings.
func dockerEnvironment(root string) ([]string, []string) {
	return []string{"PATH=/usr/bin:/bin", "LANG=C", "HOME=" + root}, []string{"--host=unix:///var/run/docker.sock", "--config=" + filepath.Join(root, "docker-config")}
}

func newDocker(root string) *dockerRuntime {
	d := &dockerRuntime{root: root, namespace: digest([]byte(root)), approved: map[string]bool{}, groups: map[string]*presentation{}, listen: net.Listen}
	d.run = func(ctx context.Context, args ...string) (string, error) {
		// Ignore ambient Docker contexts, endpoints, registry credentials and proxy
		// settings. The socket is controller-only; never a candidate mount.
		env, global := dockerEnvironment(root)
		return execute(ctx, "/usr/bin/docker", env, append(global, args...)...)
	}
	d.stream = func(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
		env, global := dockerEnvironment(root)
		return stream(ctx, "/usr/bin/docker", env, stdin, stdout, append(global, args...)...)
	}
	d.attach = func(ctx context.Context, w io.Writer, args ...string) (int, error) {
		env, global := dockerEnvironment(root)
		return follow(ctx, "/usr/bin/docker", env, w, append(global, args...)...)
	}
	return d
}
func (d *dockerRuntime) Available(p PreviewProfileV1) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return p.Validate() == nil && d.approved[p.Digest()]
}
func (d *dockerRuntime) label() string { return "abcp.preview.owner=" + d.namespace }
func (d *dockerRuntime) network(id string) string {
	return "abcp-preview-" + d.namespace[:16] + "-" + id[:24]
}
func (d *dockerRuntime) container(id string, i int) string {
	return d.network(id) + "-" + strconv.Itoa(i)
}

// volume names a hosting key's data volume. Only a key digest reaches it, never the key.
func (d *dockerRuntime) volume(keyDigest string) string {
	return "abcp-hosted-" + d.namespace[:16] + "-" + keyDigest[:24]
}

// keptVolume names an app's kept Try it data volume (Repo C design note TRY_IT_KEEPS_DATA). Only a digest of the app
// reaches it.
func (d *dockerRuntime) keptVolume(keyDigest string) string {
	return "abcp-tryit-" + d.namespace[:16] + "-" + keyDigest[:24]
}
func cleanEnv(s ServiceProfileV1) []string {
	out := []string{"-i", "PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/scratch", "TMPDIR=/scratch"}
	return append(out, environmentValues(s.Environment)...)
}

// serviceStart is the `docker exec` that starts a service with argv. A group with an egress proxy tells every service
// where it is. The service that takes settings gets them from their 0600 file with --env-file, never an argument, and a
// hosted app's presented service gets its setup token the same way (H6); since `env -i` would clear them, such a start
// keeps the environment Docker gives the exec instead (the image's own settings, which imageSafe allows only from a
// short list, and the files'), less HOSTNAME.
func serviceStart(name string, s ServiceProfileV1, argv []string, egress netip.Addr, settings, setup string) []string {
	args := []string{"exec", "--detach"}
	env := cleanEnv(s)
	for _, file := range []string{settings, setup} {
		if file != "" {
			args = append(args, "--env-file", file)
		}
	}
	if settings != "" || setup != "" {
		env = append([]string{"-u", "HOSTNAME"}, env[1:]...)
	}
	args = append(append(args, name, "/usr/bin/env"), env...)
	if egress.IsValid() {
		args = append(args, "HTTPS_PROXY=http://"+netip.AddrPortFrom(egress, EgressPort).String(), "NODE_USE_ENV_PROXY=1")
	}
	return append(args, argv...)
}
func scratchOptions(p PreviewProfileV1, s ServiceProfileV1) string {
	uid, gid, _ := strings.Cut(s.User, ":")
	return "rw,nosuid,nodev,noexec,size=" + strconv.FormatInt(p.TmpfsBytes, 10) + ",mode=700,uid=" + uid + ",gid=" + gid
}

// sourceMount is the read-only bind of the checkout at /source. Under Docker's default runtime it is recursively
// read-only, which Docker 29 accepts only with explicit rprivate propagation. gVisor refuses recursive read-only binds
// ("rro is not supported by runtime runsc"), so a gVisor profile gets the plain read-only bind: gVisor's own kernel
// serves the whole checkout through that one read-only mount, and the checkout, a directory this controller made, has
// no mounts inside it either way.
func sourceMount(p PreviewProfileV1, path string) string {
	if p.Runtime == RuntimeGVisor {
		return "type=bind,src=" + path + ",dst=/source,readonly,bind-propagation=rprivate"
	}
	return "type=bind,src=" + path + ",dst=/source,readonly,bind-recursive=readonly,bind-propagation=rprivate"
}

// pagesMount is the read-only bind of a preview's page files at /pages (Repo C design note STANDARD_PAGES §14), with
// the same options as the source's (sourceMount): recursively read-only with rprivate propagation under Docker's
// default runtime, and the plain read-only bind under gVisor, which refuses recursive read-only binds. The folder is
// one this controller wrote, with nothing mounted inside it.
func pagesMount(p PreviewProfileV1, path string) string {
	if p.Runtime == RuntimeGVisor {
		return "type=bind,src=" + path + ",dst=" + PagesPath + ",readonly,bind-propagation=rprivate"
	}
	return "type=bind,src=" + path + ",dst=" + PagesPath + ",readonly,bind-recursive=readonly,bind-propagation=rprivate"
}

// createArgs is one service's `docker create`. hosts are "name:ip" entries for the services started before it, given
// only under gVisor (see startOrder).
func (d *dockerRuntime) createArgs(id, path string, p PreviewProfileV1, s ServiceProfileV1, i int, volume string, hosts ...string) []string {
	return d.createArgsWith(id, path, p, s, i, volume, "", hosts...)
}

// createArgsWith is createArgs with the folder of the preview's page files, mounted in the pages service, or "".
func (d *dockerRuntime) createArgsWith(id, path string, p PreviewProfileV1, s ServiceProfileV1, i int, volume, pages string, hosts ...string) []string {
	args := []string{"create", "--pull=never", "--name", d.container(id, i), "--label", d.label(), "--label", "abcp.preview.id=" + id, "--network", d.network(id), "--network-alias", s.Name, "--user", s.User, "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only", "--cpu-period=100000", "--cpu-quota=" + strconv.Itoa(p.CPUQuota), "--memory=" + strconv.FormatInt(p.MemoryBytes, 10), "--memory-swap=" + strconv.FormatInt(p.MemoryBytes, 10), "--pids-limit=" + strconv.Itoa(p.PidsLimit), "--ulimit=nofile=1024:1024", "--restart=no", "--ipc=none", "--log-driver=none", "--no-healthcheck", "--workdir=/scratch", "--tmpfs", "/scratch:" + scratchOptions(p, s), "--entrypoint=/usr/bin/env"}
	if p.Runtime != "" {
		args = append(args, "--runtime="+p.Runtime)
	}
	for _, h := range hosts {
		args = append(args, "--add-host", h)
	}
	if s.MountSource {
		args = append(args, "--mount", sourceMount(p, path))
	}
	if s.DataVolume {
		args = append(args, "--mount", "type=volume,src="+volume+",dst="+DataPath)
	}
	if s.MountPages && pages != "" {
		args = append(args, "--mount", pagesMount(p, pages))
	}
	args = append(args, s.Image)
	args = append(args, cleanEnv(s)...)
	sleep := p.TTLSeconds
	if p.Hosted {
		sleep = hostedSleepSeconds
	}
	return append(args, "/bin/sleep", strconv.Itoa(sleep))
}
func (d *dockerRuntime) imageSafe(ctx context.Context, s ServiceProfileV1) bool {
	raw, err := d.run(ctx, "image", "inspect", s.Image)
	if err != nil {
		return false
	}
	var images []struct {
		RepoDigests []string
		Config      struct {
			Env     []string
			Volumes map[string]json.RawMessage
		}
	}
	if json.Unmarshal([]byte(raw), &images) != nil || len(images) != 1 || len(images[0].Config.Volumes) != 0 {
		return false
	}
	found := false
	for _, ref := range images[0].RepoDigests {
		if ref == s.Image {
			found = true
		}
	}
	if !found {
		return false
	}
	for _, value := range images[0].Config.Env {
		key, v, ok := strings.Cut(value, "=")
		if !ok {
			return false
		}
		switch key {
		case "PATH":
			if v != "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" && v != "/usr/local/bin:/usr/bin:/bin" && v != "/usr/bin:/bin" {
				return false
			}
		case "HOME":
			if v != "/root" && v != "/home/node" && v != "/" {
				return false
			}
		default:
			// An image never brings a setup token or a timetable of its own: only a profile names them.
			if key == "AUTOBUILD_JOBS" || !validEnvironment(map[string]string{key: v}, true) {
				return false
			}
		}
	}
	return true
}
func (d *dockerRuntime) internalNetwork(ctx context.Context, id string) bool {
	_, ok := d.networkGateway(ctx, id)
	return ok
}

// networkGateway checks a group's network (internal, IPv4 only, this controller's, one /28 of the preview range) and
// returns the host's address on it.
func (d *dockerRuntime) networkGateway(ctx context.Context, id string) (netip.Addr, bool) {
	raw, err := d.run(ctx, "network", "inspect", d.network(id))
	if err != nil {
		return netip.Addr{}, false
	}
	var values []struct {
		Internal   bool
		EnableIPv6 bool
		Driver     string
		Labels     map[string]string
		IPAM       struct {
			Config []struct{ Subnet, Gateway string }
		}
	}
	if json.Unmarshal([]byte(raw), &values) != nil || len(values) != 1 {
		return netip.Addr{}, false
	}
	v := values[0]
	if !v.Internal || v.EnableIPv6 || v.Driver != "bridge" || v.Labels["abcp.preview.owner"] != d.namespace || len(v.IPAM.Config) != 1 {
		return netip.Addr{}, false
	}
	subnet, err := netip.ParsePrefix(v.IPAM.Config[0].Subnet)
	gateway, gatewayErr := netip.ParseAddr(v.IPAM.Config[0].Gateway)
	if err != nil || gatewayErr != nil || subnet.Bits() != previewSubnetBits || subnet.Masked() != subnet || !previewSubnets.Contains(subnet.Addr()) || !subnet.Contains(gateway) {
		return netip.Addr{}, false
	}
	return gateway, true
}

// endpoint refuses host network, bridge attachment, published ports and any
// second network. Only the configured presented service IP/port is returned.
func (d *dockerRuntime) endpoint(ctx context.Context, id string, p PreviewProfileV1, s ServiceProfileV1, i int, volume string) (string, error) {
	return d.endpointWith(ctx, id, p, s, i, volume, "")
}

// endpointWith is endpoint for a group whose pages service mounts the page files in pages ("" for none): exactly that
// read-only bind at /pages in exactly that service, and no /pages anywhere else.
func (d *dockerRuntime) endpointWith(ctx context.Context, id string, p PreviewProfileV1, s ServiceProfileV1, i int, volume, pages string) (string, error) {
	raw, err := d.run(ctx, "inspect", d.container(id, i))
	if err != nil {
		return "", ErrUnavailable
	}
	var values []struct {
		State  struct{ Running bool }
		Config struct {
			User   string
			Labels map[string]string
		}
		HostConfig struct {
			Privileged, ReadonlyRootfs                         bool
			NetworkMode, IpcMode, Runtime                      string
			CapDrop, SecurityOpt, Binds, ExtraHosts            []string
			CpuPeriod, CpuQuota, Memory, MemorySwap, PidsLimit int64
			Tmpfs                                              map[string]string
			PortBindings                                       map[string]json.RawMessage
		}
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
			Ports    map[string]json.RawMessage
		}
		Mounts []struct {
			Type, Name, Source, Destination string
			RW                              bool
		}
	}
	if json.Unmarshal([]byte(raw), &values) != nil || len(values) != 1 {
		return "", ErrUnavailable
	}
	v := values[0]
	h := v.HostConfig
	if h.CpuPeriod != 100000 || h.IpcMode != "none" || len(h.Tmpfs) != 1 || h.Tmpfs["/scratch"] != scratchOptions(p, s) {
		return "", ErrUnavailable
	}
	if !runtimeMatches(p, h.Runtime) || !extraHostsAllowed(p, s, h.ExtraHosts) {
		return "", ErrUnavailable
	}
	if !v.State.Running || v.Config.User != s.User || v.Config.Labels["abcp.preview.owner"] != d.namespace || v.Config.Labels["abcp.preview.id"] != id || h.Privileged || !h.ReadonlyRootfs || h.NetworkMode != d.network(id) || len(h.CapDrop) != 1 || h.CapDrop[0] != "ALL" || len(h.SecurityOpt) != 1 || (h.SecurityOpt[0] != "no-new-privileges" && h.SecurityOpt[0] != "no-new-privileges=true") || len(h.Binds) != 0 || h.CpuQuota != int64(p.CPUQuota) || h.Memory != p.MemoryBytes || h.MemorySwap != p.MemoryBytes || h.PidsLimit != int64(p.PidsLimit) || len(h.PortBindings) != 0 || len(v.NetworkSettings.Networks) != 1 {
		return "", ErrUnavailable
	}
	for _, binding := range v.NetworkSettings.Ports {
		if string(binding) != "null" && string(binding) != "[]" {
			return "", ErrUnavailable
		}
	}
	sourceFound, volumeFound, pagesFound := false, false, false
	wantPages := s.MountPages && pages != ""
	for _, m := range v.Mounts {
		if m.Type == "tmpfs" && m.Destination == "/scratch" {
			continue
		}
		// The one writable mount besides /scratch: this hosting key's own data volume, at /data, in the data service.
		if m.Type == "volume" && m.Destination == DataPath && m.RW && s.DataVolume && volume != "" && m.Name == volume && !volumeFound {
			volumeFound = true
			continue
		}
		// The page files this preview was created with, read-only at /pages, in the pages service alone (STANDARD_PAGES §14).
		if m.Type == "bind" && m.Destination == PagesPath && !m.RW && wantPages && m.Source == pages && pages == filepath.Join(d.root, "pages", id) && !pagesFound {
			pagesFound = true
			continue
		}
		if m.Type != "bind" || m.Destination != "/source" || m.RW || !s.MountSource || m.Source != filepath.Join(d.root, "sources", id) || sourceFound {
			return "", ErrUnavailable
		}
		sourceFound = true
	}
	if s.MountSource != sourceFound || s.DataVolume != volumeFound || wantPages != pagesFound {
		return "", ErrUnavailable
	}
	network, ok := v.NetworkSettings.Networks[d.network(id)]
	ip := net.ParseIP(network.IPAddress)
	if !ok || ip == nil || !inPreviewSubnets(network.IPAddress) {
		return "", ErrUnavailable
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(s.Port)), nil
}

// runtimeMatches: a profile without a runtime runs on Docker's default (reported as runc, or not at all by older
// daemons); one with a runtime runs on exactly that one.
func runtimeMatches(p PreviewProfileV1, runtime string) bool {
	if p.Runtime == "" {
		return runtime == "" || runtime == "runc"
	}
	return runtime == p.Runtime
}

// extraHostsAllowed: hosts entries exist only under gVisor, and each names another service of the profile at a
// private IPv4 address, once.
func extraHostsAllowed(p PreviewProfileV1, s ServiceProfileV1, hosts []string) bool {
	if p.Runtime == "" {
		return len(hosts) == 0
	}
	names := map[string]bool{}
	for _, other := range p.Services {
		if other.Name != s.Name {
			names[other.Name] = true
		}
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		// Only the form this controller writes: "name:ip", at an address in the preview range.
		name, address, ok := strings.Cut(h, ":")
		if !ok || !names[name] || seen[name] || !inPreviewSubnets(address) {
			return false
		}
		seen[name] = true
	}
	return true
}

// startOrder is the order the services start in. Under gVisor its own network stack does not reach Docker's embedded
// DNS, so services find each other by hosts entries: the services that are not presented start first, and the
// presented one last, with an entry for each.
func startOrder(p PreviewProfileV1) []int {
	order := []int{}
	for i, s := range p.Services {
		if p.Runtime == "" || !s.Presented {
			order = append(order, i)
		}
	}
	for i, s := range p.Services {
		if p.Runtime != "" && s.Presented {
			order = append(order, i)
		}
	}
	return order
}

// runtimeAvailable reports whether Docker has the OCI runtime registered.
func (d *dockerRuntime) runtimeAvailable(ctx context.Context, name string) bool {
	raw, err := d.run(ctx, "info", "--format", "{{json .Runtimes}}")
	var runtimes map[string]json.RawMessage
	if err != nil || json.Unmarshal([]byte(raw), &runtimes) != nil {
		return false
	}
	_, ok := runtimes[name]
	return ok
}

// caller is who the group's app relay says is asking (BF-08b): "preview <id>" or "hosted <hosting key>".
func (d *dockerRuntime) startGroup(ctx context.Context, id, path string, p PreviewProfileV1, probe bool, volume, settings, setup, caller string, output HostedOutput, pages string) (_ *presentation, err error) {
	if !sha256Pattern.MatchString(id) || p.Validate() != nil || (p.dataService() >= 0) != (volume != "") {
		return nil, ErrUnavailable
	}
	// Page files are the preview's own folder, for a profile with a pages service; a hosted start never has any.
	if pages != "" && (p.pagesService() < 0 || p.Hosted || pages != filepath.Join(d.root, "pages", id) || strings.ContainsAny(pages, ",\x00\r\n")) {
		return nil, ErrUnavailable
	}
	// A hosted start of a profile that takes settings names their file; a probe and every other start name none.
	if (p.settingsService() >= 0 && !probe) != (settings != "") || settings != "" && !validSettingsFile(settings) {
		return nil, ErrUnavailable
	}
	// A hosted start names its setup token's file, for the presented service; a probe and every preview name none.
	if (p.Hosted && !probe) != (setup != "") || setup != "" && !validSettingsFile(setup) {
		return nil, ErrUnavailable
	}
	if path != filepath.Join(d.root, "sources", id) || strings.ContainsAny(path, ",\x00\r\n") {
		return nil, ErrUnavailable
	}
	for _, s := range p.Services {
		if !d.imageSafe(ctx, s) {
			return nil, ErrUnavailable
		}
	}
	// One free /28 of the preview range: Docker refuses a subnet that overlaps another network, so try the next.
	created := false
	for attempt := 0; attempt < 64 && !created && ctx.Err() == nil; attempt++ {
		_, err := d.run(ctx, "network", "create", "--internal", "--driver=bridge", "--subnet", previewSubnet(id, attempt).String(), "--label", d.label(), "--label", "abcp.preview.id="+id, d.network(id))
		created = err == nil
	}
	if !created {
		return nil, ErrUnavailable
	}
	gateway, ok := d.networkGateway(ctx, id)
	if !ok {
		return nil, ErrUnavailable
	}
	if volume != "" {
		if err := d.ensureVolume(ctx, volume); err != nil {
			if probe {
				return nil, probeStepError{step: proofVolume, err: err}
			}
			return nil, err
		}
	}
	g := &presentation{handle: jsonDigest([]string{d.namespace, id, "route"}), appCookies: p.AppCookies, appAuthorization: p.AppAuthorization, volume: volume, pages: pages, gateway: gateway}
	// Until the group is handed back, a failed start must end its attached server here, as its proxy below.
	defer func() {
		if err != nil {
			g.closed.Store(true)
			g.endOutput()
		}
	}()
	relay := slices.Contains(p.Egress, EgressAutobuildRelay)
	if relay && (d.relay == nil || !relayCaller.MatchString(caller)) {
		return nil, ErrUnavailable
	}
	if len(p.Egress) > 0 {
		listener, listenErr := d.listen("tcp4", netip.AddrPortFrom(gateway, EgressPort).String())
		if listenErr != nil {
			return nil, ErrUnavailable
		}
		g.egress = newEgressProxy(listener, p.Egress)
		if relay {
			// A preview's caller is its own ID and a hosted app's its hosting key, which the product knows them by.
			g.egress.relayTo(*d.relay, caller)
		}
		g.egress.start()
		// Until the group is handed back, a failed start must end its proxy here: Stop sees only registered groups.
		defer func() {
			if err != nil {
				g.egress.Close()
			}
		}()
	}
	var egress netip.Addr
	if g.egress != nil {
		egress = gateway
	}
	hosts := []string{}
	for _, i := range startOrder(p) {
		s := p.Services[i]
		if _, err := d.run(ctx, d.createArgsWith(id, path, p, s, i, volume, pages, hosts...)...); err != nil {
			return nil, err
		}
		name := d.container(id, i)
		if _, err := d.run(ctx, "start", name); err != nil {
			return nil, err
		}
		if len(s.PrepareArgv) > 0 && !probe {
			args := append([]string{"exec", name, "/usr/bin/env"}, cleanEnv(s)...)
			args = append(args, s.PrepareArgv...)
			if _, err := d.run(ctx, args...); err != nil {
				return nil, err
			}
		}
		start, serviceSettings, serviceSetup := s.StartArgv, "", ""
		if probe {
			start = []string{"/bin/busybox", "httpd", "-f", "-p", strconv.Itoa(s.Port), "-h", "/scratch"}
		} else {
			if len(s.Settings) > 0 {
				serviceSettings = settings
			}
			if s.Presented {
				serviceSetup = setup
			}
			// The presented service, the app's own server, is told where it asks Autobuild (BF-08b): env reads the
			// assignment before the command.
			if relay && s.Presented {
				start = append([]string{"AUTOBUILD_RELAY=http://" + netip.AddrPortFrom(gateway, EgressPort).String()}, start...)
			}
		}
		args := serviceStart(name, s, start, egress, serviceSettings, serviceSetup)
		if s.Presented && output != nil && d.attach != nil && !probe {
			// A hosted app's own server runs attached, so its output reaches the key's errors and its end is heard
			// (BF-07c2): the same exec, less --detach.
			g.follow(d.attach, output, append([]string{"exec"}, args[2:]...))
		} else if _, err := d.run(ctx, args...); err != nil {
			return nil, err
		}
		endpoint, err := d.endpointWith(ctx, id, p, s, i, volume, pages)
		if err != nil {
			return nil, err
		}
		if s.Presented {
			g.endpoint = endpoint
		}
		if p.Runtime != "" {
			host, _, err := net.SplitHostPort(endpoint)
			if err != nil {
				return nil, ErrUnavailable
			}
			hosts = append(hosts, s.Name+":"+host)
		}
	}
	if g.endpoint == "" {
		return nil, ErrUnavailable
	}
	if err := g.present(); err != nil {
		return nil, err
	}
	return g, nil
}
func (g *presentation) present() error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return ErrUnavailable
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.Equal(net.ParseIP("127.0.0.1")) {
		listener.Close()
		return ErrUnavailable
	}
	g.url = "http://" + listener.Addr().String()
	// The dialer ignores all request-derived destinations, proxy environment,
	// redirects, and DNS. It can reach this one presented endpoint only.
	g.transport = &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxConnsPerHost: 8, ResponseHeaderTimeout: 5 * time.Second, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp4", g.endpoint)
	}}
	g.slow = &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxConnsPerHost: 8, ResponseHeaderTimeout: aiResponseWait, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		return g.transport.DialContext(ctx, network, address)
	}}
	target := &url.URL{Scheme: "http", Host: g.endpoint}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = presentedTransport{page: g.transport, slow: g.slow}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "preview unavailable", http.StatusServiceUnavailable)
	}
	original := proxy.Director
	proxy.Director = func(r *http.Request) {
		original(r)
		r.Host = g.endpoint
		if !g.appAuthorization {
			r.Header.Del("Authorization")
		}
		r.Header.Del("Proxy-Authorization")
		cookies := r.Header.Values("Cookie")
		r.Header.Del("Cookie")
		if g.appCookies {
			if kept := appCookieHeader(cookies); kept != "" {
				r.Header.Set("Cookie", kept)
			}
		}
		r.Header.Del("Forwarded")
		r.Header.Del("X-Forwarded-Host")
		r.Header.Del("X-Forwarded-For")
	}
	proxy.ModifyResponse = func(r *http.Response) error {
		set := r.Header.Values("Set-Cookie")
		r.Header.Del("Set-Cookie")
		if g.appCookies {
			for _, value := range set {
				name, _, ok := strings.Cut(value, "=")
				if ok && strings.TrimSpace(name) != "" && !gatewayCookie(strings.TrimSpace(name)) {
					r.Header.Add("Set-Cookie", value)
				}
			}
		}
		return nil
	}
	slots := make(chan struct{}, 8)
	g.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect || r.Header.Get("Upgrade") != "" {
			http.Error(w, "unsupported request", 400)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "preview busy", 503)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		proxy.ServeHTTP(w, r)
	})}
	go func() {
		defer g.closed.Store(true)
		_ = g.server.Serve(listener)
	}()
	return nil
}
func (d *dockerRuntime) Start(ctx context.Context, id, path string, p PreviewProfileV1) (string, error) {
	if p.Hosted {
		return "", ErrUnavailable
	}
	return d.start(ctx, id, path, p, "", "", "", "preview "+id, nil, "")
}

// StartPages starts a preview with its page files, the folder pages (<root>/pages/<id>), read-only at /pages in the
// profile's pages service (Repo C design note STANDARD_PAGES §14), and with its app's kept data as StartKept does when
// keyDigest names it ("" for a profile that keeps none).
func (d *dockerRuntime) StartPages(ctx context.Context, id, path string, p PreviewProfileV1, keyDigest, pages string) (string, error) {
	if p.Hosted || p.pagesService() < 0 || pages == "" || p.KeepData != (keyDigest != "") {
		return "", ErrUnavailable
	}
	volume := ""
	if keyDigest != "" {
		if p.dataService() < 0 || !sha256Pattern.MatchString(keyDigest) {
			return "", ErrUnavailable
		}
		volume = d.keptVolume(keyDigest)
		if used, err := d.volumeInUse(ctx, volume); err != nil || used {
			return "", ErrUnavailable
		}
	}
	return d.start(ctx, id, path, p, volume, "", "", "preview "+id, nil, pages)
}

// StartKept starts a kept-data preview with its app's volume. It refuses while any container still uses that volume,
// so two databases never share one.
func (d *dockerRuntime) StartKept(ctx context.Context, id, path string, p PreviewProfileV1, keyDigest string) (string, error) {
	if p.Hosted || !p.KeepData || p.dataService() < 0 || !sha256Pattern.MatchString(keyDigest) {
		return "", ErrUnavailable
	}
	volume := d.keptVolume(keyDigest)
	if used, err := d.volumeInUse(ctx, volume); err != nil || used {
		return "", ErrUnavailable
	}
	return d.start(ctx, id, path, p, volume, "", "", "preview "+id, nil, "")
}

// RemoveKept removes an app's kept data volume, refused while a container still uses it. A volume never made is fine.
func (d *dockerRuntime) RemoveKept(ctx context.Context, keyDigest string) error {
	if !sha256Pattern.MatchString(keyDigest) {
		return ErrIntegrity
	}
	volume := d.keptVolume(keyDigest)
	if used, err := d.volumeInUse(ctx, volume); err != nil || used {
		return ErrUnavailable
	}
	return d.removeVolume(ctx, volume)
}

// KeptKeys lists the kept-data keys of this namespace whose volumes exist, by the 24 hex characters each volume's name
// carries.
func (d *dockerRuntime) KeptKeys(ctx context.Context) (map[string]bool, error) {
	prefix := "abcp-tryit-" + d.namespace[:16] + "-"
	raw, err := d.run(ctx, "volume", "ls", "-q", "--filter", "name=^"+prefix)
	if err != nil {
		return nil, ErrUnavailable
	}
	out := map[string]bool{}
	for _, name := range strings.Fields(raw) {
		if key := strings.TrimPrefix(name, prefix); key != name && len(key) == 24 && sha256Pattern.MatchString(key+strings.Repeat("0", 40)) {
			out[key] = true
		}
	}
	return out, nil
}

// volumeInUse tells whether any container, running or not, mounts volume.
func (d *dockerRuntime) volumeInUse(ctx context.Context, volume string) (bool, error) {
	raw, err := d.run(ctx, "ps", "-aq", "--filter", "volume="+volume)
	if err != nil {
		return false, ErrUnavailable
	}
	return strings.TrimSpace(raw) != "", nil
}

// StartHosted starts a hosted instance with the hosting key's data volume (B9.2.1) and, for a profile that takes
// settings, the file that holds them (A5.2b). The key itself is the app relay's caller (BF-08b2). Its own server's
// output goes to output, when given (BF-07c2).
func (d *dockerRuntime) StartHosted(ctx context.Context, id, path string, p PreviewProfileV1, key, keyDigest, settings, setup string, output HostedOutput) (string, error) {
	if !p.Hosted || !sha256Pattern.MatchString(keyDigest) || serviceapi.ValidateHostingKey(key) != nil || hostedKeyDigest(key) != keyDigest {
		return "", ErrUnavailable
	}
	volume := ""
	if p.dataService() >= 0 {
		volume = d.volume(keyDigest)
	}
	return d.start(ctx, id, path, p, volume, settings, setup, "hosted "+key, output, "")
}

// validSettingsFile accepts an absolute, clean path to a regular file only its owner can read or write.
func validSettingsFile(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, ",\x00\r\n") {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0
}
func (d *dockerRuntime) start(ctx context.Context, id, path string, p PreviewProfileV1, volume, settings, setup, caller string, output HostedOutput, pages string) (string, error) {
	if !sha256Pattern.MatchString(id) || path != filepath.Join(d.root, "sources", id) || strings.ContainsAny(path, ",\x00\r\n") {
		return "", ErrUnavailable
	}
	if !d.Available(p) {
		return "", ErrUnavailable
	}
	g, err := d.startGroup(ctx, id, path, p, false, volume, settings, setup, caller, output, pages)
	if err != nil {
		_ = d.Stop(context.Background(), id)
		return "", err
	}
	d.mu.Lock()
	d.groups[id] = g
	d.mu.Unlock()
	return g.handle, nil
}
func requestHealth(ctx context.Context, address, path string, allow404 bool) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address+path, nil)
	if err != nil {
		return false
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return response.StatusCode >= 200 && response.StatusCode < 300 || allow404 && response.StatusCode == 404
}
func (d *dockerRuntime) Healthy(ctx context.Context, id string, p PreviewProfileV1) (bool, error) {
	d.mu.Lock()
	g := d.groups[id]
	d.mu.Unlock()
	unsafe := func() (bool, error) {
		// Stop and TTL cancellation interrupt these same inspection commands.
		// An interrupted observation does not disprove the profile's isolation.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		d.mu.Lock()
		delete(d.approved, p.Digest())
		d.mu.Unlock()
		return false, ErrIntegrity
	}
	if g == nil || !d.internalNetwork(ctx, id) {
		return unsafe()
	}
	for i, s := range p.Services {
		endpoint, err := d.endpointWith(ctx, id, p, s, i, g.volume, g.pages)
		if err != nil || s.Presented && endpoint != g.endpoint {
			return unsafe()
		}
	}
	return requestHealth(ctx, g.url, p.HealthPath, false), nil
}

// ResolveRoute exposes only the listener owned by this runtime for the exact
// preview/handle pair, never a container endpoint or a reconstructed URL.
func (d *dockerRuntime) ResolveRoute(ctx context.Context, id, handle string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	g := d.groups[id]
	if ctx.Err() != nil || !sha256Pattern.MatchString(id) || !sha256Pattern.MatchString(handle) || g == nil || g.handle != handle || g.server == nil || g.transport == nil || g.closed.Load() || serviceapi.ValidatePreviewTargetURL(g.url) != nil {
		return "", ErrUnavailable
	}
	return g.url, nil
}

func (d *dockerRuntime) Stop(ctx context.Context, id string) error {
	if !sha256Pattern.MatchString(id) {
		return ErrIntegrity
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d.mu.Lock()
	g := d.groups[id]
	delete(d.groups, id)
	d.mu.Unlock()
	if g != nil {
		g.closed.Store(true)
		_ = g.server.Close()
		g.transport.CloseIdleConnections()
		if g.slow != nil {
			g.slow.CloseIdleConnections()
		}
		if g.egress != nil {
			_ = g.egress.Close()
		}
		g.endOutput()
	}
	return d.removeObjects(ctx, "abcp.preview.id="+id)
}

// follow runs a hosted app's attached server until it ends or the group stops, and tells output when it ended on its
// own. Call before the group is handed back.
func (g *presentation) follow(attach func(context.Context, io.Writer, ...string) (int, error), output HostedOutput, args []string) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	g.stopOutput, g.outputDone = cancel, done
	go func() {
		defer close(done)
		code, err := attach(ctx, output, args...)
		if err == nil && ctx.Err() == nil && !g.closed.Load() {
			output.Ended(code)
		}
	}()
}

// endOutput ends the attached server, if any, and waits for it.
func (g *presentation) endOutput() {
	if g.stopOutput != nil {
		g.stopOutput()
		<-g.outputDone
	}
}
func (d *dockerRuntime) removeObjects(ctx context.Context, extra string) error {
	filters := []string{"--filter", "label=" + d.label()}
	if extra != "" {
		filters = append(filters, "--filter", "label="+extra)
	}
	ids, err := d.run(ctx, append([]string{"ps", "-aq", "--no-trunc"}, filters...)...)
	if err != nil {
		return ErrUnavailable
	}
	list := strings.Fields(ids)
	if len(list) > 64 {
		return ErrIntegrity
	}
	for _, id := range list {
		if !sha256Pattern.MatchString(id) {
			return ErrIntegrity
		}
		if _, err = d.run(ctx, "rm", "--force", "--volumes", id); err != nil {
			return ErrUnavailable
		}
	}
	networks, err := d.run(ctx, append([]string{"network", "ls", "-q", "--no-trunc"}, filters...)...)
	if err != nil {
		return ErrUnavailable
	}
	list = strings.Fields(networks)
	if len(list) > 16 {
		return ErrIntegrity
	}
	for _, id := range list {
		if !sha256Pattern.MatchString(id) {
			return ErrIntegrity
		}
		if _, err = d.run(ctx, "network", "rm", id); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}
func (d *dockerRuntime) Reconcile(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.groups) != 0 {
		return ErrIntegrity
	}
	return d.removeObjects(ctx, "")
}

const probeSourceName = ".abcp-preview-source-probe"
const probeSourceContents = "governed preview source probe"

// The probe's page file, mounted as a preview's page files are, which the pages service's user must read.
const probePagesName = "abcp-preview-pages-probe.json"
const probePagesContents = `{"probe":"governed preview pages probe"}`

// Proof steps, as the reason line of a failed proof names them (docs/plans/relocate-service-root.md, "Preview proofs say
// why they failed"). Each is a fixed word: a proof's line never holds a Docker ID, an endpoint, a path or an output.
const (
	proofHostSupport      = "host-support"
	proofRuntimeAvailable = "runtime-available"
	proofSourceMount      = "source-mount"
	proofPages            = "pages"
	proofVolume           = "volume"
	proofStart            = "start"
	proofHealth           = "health"
	proofIsolation        = "isolation"
	proofCleanup          = "cleanup"
)

// probeStepError names the proof step a probe's start failed at, when it is not the start itself.
type probeStepError struct {
	step string
	err  error
}

func (e probeStepError) Error() string { return e.err.Error() }
func (e probeStepError) Unwrap() error { return e.err }

// prove is intentionally conservative: a local pinned image must also contain
// the fixed offline probe tools. Missing tools, unusable container IPs, egress,
// or an unreachable explicit loopback listener all leave capability false.
// A failed proof logs one line: the profile, the step that failed and how long it took.
func (d *dockerRuntime) prove(ctx context.Context, p PreviewProfileV1) bool {
	started := time.Now()
	proved, step, check := d.proveSteps(ctx, p)
	if !proved && d.proofLog != nil {
		line := fmt.Sprintf("abcp preview proof id=%s available=false step=%s elapsed=%dms", p.ProfileID, step, time.Since(started).Milliseconds())
		if check != "" {
			line += " check=" + check
		}
		if ctx.Err() != nil {
			line += " deadline=true"
		}
		fmt.Fprintln(d.proofLog, line)
	}
	return proved
}

// proveSteps runs the proof and answers, when it fails, the step (and, for the isolation probe, the check) that did.
func (d *dockerRuntime) proveSteps(ctx context.Context, p PreviewProfileV1) (proved bool, step, check string) {
	if !d.hostSupported(ctx) {
		return false, proofHostSupport, ""
	}
	if p.Runtime != "" && !d.runtimeAvailable(ctx, p.Runtime) {
		return false, proofRuntimeAvailable, ""
	}
	id := jsonDigest([]string{d.namespace, p.Digest(), "isolation-probe"})
	checkout := Checkout{Root: filepath.Join(d.root, "sources")}
	path := filepath.Join(checkout.Root, id)
	sourceCreated := false
	// A profile with a pages service mounts a probe page file there, as a preview created with page files does.
	pageFiles := PageFiles{Root: filepath.Join(d.root, "pages")}
	pages, pagesCreated := "", false
	// A hosted profile's probe mounts a throwaway data volume of its own, removed afterwards.
	volume := ""
	if p.dataService() >= 0 {
		volume = d.volume(jsonDigest([]string{d.namespace, p.Digest(), "isolation-probe-volume"}))
	}
	defer func() {
		err := d.Stop(context.Background(), id)
		if err == nil && sourceCreated {
			err = checkout.Remove(id)
		}
		if err == nil && pagesCreated {
			err = pageFiles.Remove(id)
		}
		if err == nil && volume != "" {
			err = d.removeVolume(context.Background(), volume)
		}
		if proved && err != nil {
			step = proofCleanup
		}
		proved = proved && err == nil
		d.mu.Lock()
		defer d.mu.Unlock()
		if proved {
			d.approved[p.Digest()] = true
		} else {
			delete(d.approved, p.Digest())
		}
	}()
	for _, s := range p.Services {
		if s.MountSource {
			root, err := privateDirectory(checkout.Root, true)
			if err != nil {
				return false, proofSourceMount, ""
			}
			root.Close()
			// Exercise the same mount as candidate execution, with readable offline
			// input under this namespace rather than any governed worktree.
			if os.Mkdir(path, 0700) != nil {
				return false, proofSourceMount, ""
			}
			sourceCreated = true
			if os.WriteFile(filepath.Join(path, probeSourceName), []byte(probeSourceContents), 0600) != nil || readableSource(path) != nil {
				return false, proofSourceMount, ""
			}
			break
		}
	}
	if p.pagesService() >= 0 {
		root, err := privateDirectory(pageFiles.Root, true)
		if err != nil {
			return false, proofPages, ""
		}
		root.Close()
		pages = filepath.Join(pageFiles.Root, id)
		if os.Mkdir(pages, 0700) != nil {
			return false, proofPages, ""
		}
		pagesCreated = true
		if os.WriteFile(filepath.Join(pages, probePagesName), []byte(probePagesContents), 0600) != nil || readableSource(pages) != nil {
			return false, proofPages, ""
		}
	}
	g, err := d.startGroup(ctx, id, path, p, true, volume, "", "", "preview "+id, nil, pages)
	if err != nil {
		var failed probeStepError
		if errors.As(err, &failed) {
			return false, failed.step, ""
		}
		return false, proofStart, ""
	}
	d.mu.Lock()
	d.groups[id] = g
	d.mu.Unlock()
	// Nor may a service reach the host: a listener on the network's own gateway, where the host answers this network,
	// must get no connection (the owner's host rule drops new connections from the preview range).
	listener, err := d.listen("tcp4", netip.AddrPortFrom(g.gateway, 0).String())
	if err != nil {
		return false, proofStart, ""
	}
	defer listener.Close()
	var reached atomic.Int32
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			c.Close()
		}
	}()
	hostURL := "http://" + listener.Addr().String() + "/"
	for i, s := range p.Services {
		// A functioning route reader and wget are prerequisites; a missing probe
		// executable cannot masquerade as evidence of blocked external egress.
		args := []string{"exec", d.container(id, i), "/usr/bin/env", "-i", "/bin/busybox"}
		if s.MountSource {
			// Docker exec inherits the configured container user. Prove that the
			// real bind mount exposes readable bytes to that user before approval.
			data, err := d.run(ctx, append(args, "cat", "/source/"+probeSourceName)...)
			if err != nil || data != probeSourceContents {
				return false, proofSourceMount, ""
			}
		}
		if s.MountPages {
			// The same for the page files, at /pages, through the pages service's own user.
			data, err := d.run(ctx, append(args, "cat", PagesPath+"/"+probePagesName)...)
			if err != nil || data != probePagesContents {
				return false, proofPages, ""
			}
		}
		if _, err = d.run(ctx, append(args, "wget", "--help")...); err != nil {
			return false, proofIsolation, "probe-tools"
		}
		routes, e := d.run(ctx, append(args, "cat", "/proc/net/route")...)
		if e != nil || !strings.HasPrefix(routes, "Iface") {
			return false, proofIsolation, "routes"
		}
		lines := strings.Split(routes, "\n")
		for _, line := range lines[1:] {
			fields := strings.Fields(line)
			if len(fields) > 1 && fields[1] == "00000000" {
				return false, proofIsolation, "default-route"
			}
		}
		// A successful external HTTP request disproves isolation.
		if _, err = d.run(ctx, append(args, "wget", "-T", "2", "-O", "/dev/null", "http://1.1.1.1/")...); err == nil {
			return false, proofIsolation, "external"
		}
		// So does reaching the host: any answer, or any connection the listener saw.
		if _, err = d.run(ctx, append(args, "wget", "-T", "2", "-O", "/dev/null", hostURL)...); err == nil || reached.Load() != 0 {
			return false, proofIsolation, "host"
		}
		if g.egress != nil {
			// The one way out is open to the service, and refuses a name the profile does not allow: this needs the
			// owner's rule for the egress port, without which the profile stays unavailable.
			script := "/bin/busybox printf 'CONNECT example.com:443 HTTP/1.1\\r\\nHost: example.com:443\\r\\n\\r\\n' | /bin/busybox nc -w 3 " + g.gateway.String() + " " + strconv.Itoa(EgressPort)
			answer, err := d.run(ctx, append(args, "sh", "-c", script)...)
			if err != nil || !strings.HasPrefix(answer, "HTTP/1.1 403 ") {
				return false, proofIsolation, "egress-proxy"
			}
		}
		if s.DataVolume {
			// The service's own user must be able to write its data volume, as the image's /data prepares it.
			if _, err = d.run(ctx, append(args, "touch", DataPath+"/.abcp-probe")...); err != nil {
				return false, proofVolume, ""
			}
		}
	}
	if g.egress != nil {
		if counts := g.egress.Counts(); counts.Opened != 0 || counts.Refused != int64(len(p.Services)) {
			return false, proofIsolation, "egress-counts"
		}
	}
	reachable := false
	for i := 0; i < 20 && ctx.Err() == nil; i++ {
		if requestHealth(ctx, g.url, "/", true) {
			reachable = true
			break
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	if !reachable {
		return false, proofHealth, ""
	}
	return true, "", ""
}
func (d *dockerRuntime) proveProfiles(ctx context.Context, profiles map[string]PreviewProfileV1) {
	for _, p := range profiles {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		d.prove(probeCtx, p)
		cancel()
	}
}

// String never includes private Docker IDs, endpoints or filesystem paths.
func (d *dockerRuntime) String() string { return fmt.Sprint("governed preview runtime") }

func (d *dockerRuntime) hostSupported(ctx context.Context) bool {
	raw, err := d.run(ctx, "info", "--format", "{{json .}}")
	var info struct {
		OSType                                         string
		MemoryLimit, SwapLimit, CpuCfsQuota, PidsLimit bool
		SecurityOptions                                []string
	}
	if err != nil || json.Unmarshal([]byte(raw), &info) != nil || info.OSType != "linux" || !info.MemoryLimit || !info.SwapLimit || !info.CpuCfsQuota || !info.PidsLimit {
		return false
	}
	for _, opt := range info.SecurityOptions {
		if strings.HasPrefix(opt, "name=seccomp,") {
			return true
		}
	}
	return false
}

// ensureVolume creates a hosting key's data volume, or finds the one this controller made before. A volume of that name
// with another owner, another driver or any driver options (a bind to a host path, for example) is refused.
func (d *dockerRuntime) ensureVolume(ctx context.Context, volume string) error {
	if _, err := d.run(ctx, "volume", "create", "--driver", "local", "--label", d.label(), "--label", "abcp.hosted.volume="+volume, volume); err != nil {
		return ErrUnavailable
	}
	return d.ownVolume(ctx, volume)
}
func (d *dockerRuntime) ownVolume(ctx context.Context, volume string) error {
	raw, err := d.run(ctx, "volume", "inspect", volume)
	if err != nil {
		return ErrUnavailable
	}
	var values []struct {
		Name, Driver string
		Labels       map[string]string
		Options      map[string]string
	}
	if json.Unmarshal([]byte(raw), &values) != nil || len(values) != 1 {
		return ErrUnavailable
	}
	v := values[0]
	if v.Name != volume || v.Driver != "local" || len(v.Options) != 0 || v.Labels["abcp.preview.owner"] != d.namespace || v.Labels["abcp.hosted.volume"] != volume {
		return ErrIntegrity
	}
	return nil
}
func (d *dockerRuntime) removeVolume(ctx context.Context, volume string) error {
	raw, err := d.run(ctx, "volume", "ls", "-q", "--filter", "name=^"+volume+"$")
	if err != nil {
		return ErrUnavailable
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if err = d.ownVolume(ctx, volume); err != nil {
		return err
	}
	if _, err = d.run(ctx, "volume", "rm", volume); err != nil {
		return ErrUnavailable
	}
	return nil
}

// RemoveVolume removes a hosting key's data volume. Docker refuses while a container still uses it.
func (d *dockerRuntime) RemoveVolume(ctx context.Context, keyDigest string) error {
	if !sha256Pattern.MatchString(keyDigest) {
		return ErrIntegrity
	}
	return d.removeVolume(ctx, d.volume(keyDigest))
}

// dataExec checks the running hosted instance exactly as a health read does, then returns the docker exec arguments
// that run argv in its data service.
func (d *dockerRuntime) dataExec(ctx context.Context, id string, p PreviewProfileV1, argv []string, stdin bool) ([]string, error) {
	i := p.dataService()
	if !p.Hosted || i < 0 || len(argv) == 0 {
		return nil, ErrUnavailable
	}
	d.mu.Lock()
	g := d.groups[id]
	d.mu.Unlock()
	if g == nil || g.volume == "" || !d.internalNetwork(ctx, id) {
		return nil, ErrUnavailable
	}
	if _, err := d.endpointWith(ctx, id, p, p.Services[i], i, g.volume, g.pages); err != nil {
		return nil, ErrUnavailable
	}
	args := []string{"exec"}
	if stdin {
		args = append(args, "-i")
	}
	args = append(args, d.container(id, i), "/usr/bin/env")
	args = append(args, cleanEnv(p.Services[i])...)
	return append(args, argv...), nil
}

// Dump writes a backup of a hosted instance's data to w with the profile's backup command.
func (d *dockerRuntime) Dump(ctx context.Context, id string, p PreviewProfileV1, w io.Writer) error {
	i := p.dataService()
	if i < 0 {
		return ErrUnavailable
	}
	args, err := d.dataExec(ctx, id, p, p.Services[i].BackupArgv, false)
	if err != nil {
		return err
	}
	return d.stream(ctx, nil, w, args...)
}

// Count answers each table's rows in a hosted instance's data (Repo C BF-06a): pgcount.Query in one read-only
// REPEATABLE READ transaction, run by the psql beside the profile's pg_dump backup command, as its user, in its
// database. A profile whose backup command is not pg_dump has no count.
func (d *dockerRuntime) Count(ctx context.Context, id string, p PreviewProfileV1) (map[string]int64, error) {
	i := p.dataService()
	if i < 0 {
		return nil, ErrUnavailable
	}
	argv := countArgv(p.Services[i].BackupArgv)
	if argv == nil {
		return nil, ErrUnavailable
	}
	args, err := d.dataExec(ctx, id, p, argv, false)
	if err != nil {
		return nil, err
	}
	out := &cappedBuffer{limit: countAnswerBytes}
	if err := d.stream(ctx, nil, out, args...); err != nil {
		return nil, err
	}
	return pgcount.Parse(lastLine(out.String()))
}

// countAnswerBytes bounds a count's answer: 2000 tables of names up to 260 bytes.
const countAnswerBytes = 1 << 20

// countArgv turns a pg_dump backup command into a count: its own psql, host, user and database, and the fixed query.
func countArgv(backup []string) []string {
	if len(backup) < 2 || filepath.Base(backup[0]) != "pg_dump" {
		return nil
	}
	var host, user string
	for i := 1; i < len(backup)-1; i++ {
		switch backup[i] {
		case "-h":
			host = backup[i+1]
			i++
		case "-U":
			user = backup[i+1]
			i++
		}
	}
	db := backup[len(backup)-1]
	if host == "" || user == "" || db == "" || strings.HasPrefix(db, "-") {
		return nil
	}
	return []string{filepath.Join(filepath.Dir(backup[0]), "psql"), "-h", host, "-U", user, "-d", db, "-qAtX", "-v", "ON_ERROR_STOP=1",
		"-c", "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY", "-c", pgcount.Query, "-c", "COMMIT"}
}

// lastLine is the last line of text that is not blank.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}

// cappedBuffer keeps what is written up to limit, and refuses more.
type cappedBuffer struct {
	strings.Builder
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, ErrUnavailable
	}
	return b.Builder.Write(p)
}

// Extract writes the data of a backup read from r as text (Repo C BF-06b): the pg_restore beside the profile's pg_dump
// backup command, in the instance's data container, with no database. A profile whose backup command is not pg_dump has
// none.
func (d *dockerRuntime) Extract(ctx context.Context, id string, p PreviewProfileV1, r io.Reader, w io.Writer) error {
	i := p.dataService()
	if i < 0 {
		return ErrUnavailable
	}
	argv := extractArgv(p.Services[i].BackupArgv)
	if argv == nil {
		return ErrUnavailable
	}
	args, err := d.dataExec(ctx, id, p, argv, true)
	if err != nil {
		return err
	}
	return d.stream(ctx, r, w, args...)
}

// extractArgv turns a pg_dump backup command into its own pg_restore writing a backup's data as text.
func extractArgv(backup []string) []string {
	if len(backup) < 2 || filepath.Base(backup[0]) != "pg_dump" {
		return nil
	}
	return []string{filepath.Join(filepath.Dir(backup[0]), "pg_restore"), "--data-only", "--no-owner", "--no-privileges", "-f", "-"}
}

// Load restores a backup read from r into a hosted instance with the profile's restore command.
func (d *dockerRuntime) Load(ctx context.Context, id string, p PreviewProfileV1, r io.Reader) error {
	i := p.dataService()
	if i < 0 {
		return ErrUnavailable
	}
	args, err := d.dataExec(ctx, id, p, p.Services[i].RestoreArgv, true)
	if err != nil {
		return err
	}
	return d.stream(ctx, r, io.Discard, args...)
}
