package vm

import (
	"context"
	"net"
	"net/http"
	"time"

	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
)

type VM struct {
	ID    string
	Token string

	// ProxyCAPEM is the PEM-encoded certificate of the per-VM egress proxy
	// CA, for providers that MITM TLS. Nothing in the guest trusts it at
	// boot: the caller installs it over the runner connection, which is the
	// only way to order trust ahead of the first guest command that speaks
	// TLS. Empty when the provider relies on platform-native egress
	// controls instead, in which case the guest needs no extra anchor.
	ProxyCAPEM []byte

	// DialGuest opens a TCP connection to a port inside the guest. The guest's
	// network is a userspace stack the provider owns, so this is the only way
	// in from the host side: nothing outside the provider's process can reach
	// a server the VM is running.
	//
	// Nil when the provider cannot do ingress, which callers surface as
	// errors.ErrUnsupported.
	DialGuest func(ctx context.Context, port uint16) (net.Conn, error)
}

type RunnerConn struct {
	Listener net.Listener // non-nil for local (vsock); nil for cloud (runner connects over network)

	// ExpectedPeerCID is the vsock context-ID the guest is expected to
	// connect from. The dispatch listener wrapper rejects connections from
	// any other CID, so a second VM that learned this port cannot impersonate
	// the runner. Zero means "unknown" — the wrapper falls back to
	// trust-on-first-use, locking onto the first peer it sees.
	ExpectedPeerCID uint32
}

// BaseImage holds the canonical build artifacts produced by the image build
// pipeline. Every provider receives the same base image and converts it to
// whatever format the target platform requires.
type BaseImage struct {
	DiskImagePath string // unified EFI-bootable GPT disk image
}

// ProviderImage is the provider-specific representation of a prepared image.
// For local providers this is a no-op passthrough of the base image paths.
// For cloud providers this typically holds a cloud resource ID (e.g. AMI ID,
// GCE image name, Azure image ID) after upload/conversion.
type ProviderImage struct {
	// ID is the provider-specific image identifier. For local providers this
	// is empty; for cloud providers it is the registered image resource ID.
	ID string

	// Base is retained for providers that use the raw files directly (local).
	Base *BaseImage
}

type CreateOpts struct {
	Image            *ProviderImage
	Token            string              // one-time bootstrap token for runner registration
	OrchestratorAddr string              // for cloud providers; runner needs to know where to connect
	DiskSizeBytes    int64               // desired disk size; 0 means use default
	CPUs             uint                // desired vCPU count; 0 means use default
	MemoryBytes      uint64              // desired memory in bytes; 0 means use default
	OnConsoleOutput  func(output string) // called with serial console chunks; nil = discard

	// MaxLifetime is a failsafe: after this much wall time the provider
	// destroys the VM regardless of caller state. Zero disables the cap. Not
	// a normal control path — set it from the operator-level host config so
	// a misbehaving job can never burn an unbounded amount of host resources.
	MaxLifetime time.Duration

	// Network configures the per-VM userspace network and egress proxy.
	// Local providers create the netstack and proxy at VM-create time so
	// they share the VM's lifecycle; cloud providers may ignore this and
	// rely on platform-native egress controls.
	Network NetworkConfig
}

// NetworkConfig configures the per-VM userspace network and egress proxy.
type NetworkConfig struct {
	// AllowedHosts is the resolved superset of what the VM is permitted to
	// reach: a host pattern per entry, the TCP ports it opens, and whether TLS
	// on 443 is inspected. Wildcard entries ("*.example.com") are honoured by
	// the proxy's allowlist.
	//
	// The ports decide which listeners the VM's netstack binds, so this has to
	// be complete before the VM starts. A port added afterwards has nothing
	// listening on it.
	AllowedHosts []egressproxy.Rule

	// HostAliases maps names to the IP addresses they resolve to inside the
	// VM, from the project's `network.host_aliases`. A key is one literal
	// name or a "*.suffix" wildcard; values are IP addresses in string form.
	// The VM's DNS forwarder answers these itself rather than asking the host
	// resolver.
	HostAliases map[string]string

	// SecretInjector enriches outbound proxied requests with credentials
	// before they are sent upstream. May be nil to forward unmodified.
	SecretInjector egressproxy.SecretInjector

	// OnEgressDenied, when non-nil, is called with the hostname of each
	// connection the allowlist refuses, so a caller can tell the job why
	// something inside the VM saw its connection cut. Called from proxy
	// goroutines: it must be concurrency-safe and must not block.
	OnEgressDenied func(host string)

	// ImageCacheHandler, when non-nil, is bound on the per-VM gateway IP
	// at ImageCachePort so the VM's container runtime can use it as a
	// pull-through OCI registry mirror. Same handler is shared across
	// every VM — the cache itself is global, content-addressed, and
	// project-agnostic.
	ImageCacheHandler http.Handler

	// ImageCachePort is the TCP port for ImageCacheHandler on the gateway
	// IP. Ignored when ImageCacheHandler is nil.
	ImageCachePort uint16

	// ImageCacheUpstreams lists the registry hostnames the cache is
	// configured to mirror. The cloud-init layer turns this list into
	// one [[registry]] block per entry pointing at the gateway:port.
	ImageCacheUpstreams []string

	// NixCacheHandler, when non-nil, is bound on the per-VM gateway IP at
	// NixCachePort so Nix inside the VM can use it as a substituter in front
	// of the public binary caches. One handler serves every VM: the cache is
	// content-addressed and shared across projects.
	NixCacheHandler http.Handler

	// NixCachePort is the TCP port for NixCacheHandler on the gateway IP.
	// Ignored when NixCacheHandler is nil.
	NixCachePort uint16

	// NixCacheUpstreams lists the binary cache URLs the handler pulls
	// through, e.g. "https://cache.nixos.org". The cloud-init layer lists
	// one substituter per entry at the gateway, followed by the upstreams
	// themselves so a guest still installs when the host cache is unavailable.
	NixCacheUpstreams []string

	// NixCacheTrustedPublicKeys are added to the guest's trusted signing
	// keys. The image already trusts cache.nixos.org; an operator who adds
	// another upstream lists its key here or the guest rejects what it serves.
	NixCacheTrustedPublicKeys []string

	// GitHandler, when non-nil, is bound on the per-VM gateway IP at GitPort
	// so git in the guest can fetch from the host. Unlike the caches it is
	// not shared: each VM gets the handler of its own session, because it
	// serves that session's repository and nothing else.
	GitHandler http.Handler

	// GitPort is the TCP port for GitHandler on the gateway IP. Ignored when
	// GitHandler is nil.
	GitPort uint16
}

type Provider interface {
	Name() string

	// PrepareImage converts the canonical base image into the format required
	// by this provider. For local providers this is a passthrough. For cloud
	// providers this handles format conversion (e.g. raw→VHD) and upload,
	// returning an image ID that can be reused across multiple Create calls.
	PrepareImage(ctx context.Context, base BaseImage) (*ProviderImage, error)

	Create(ctx context.Context, opts CreateOpts) (*VM, *RunnerConn, error)
	Destroy(ctx context.Context, id string) error
	List(ctx context.Context) ([]*VM, error)
}
