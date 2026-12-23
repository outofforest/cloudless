package host

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cavaliergopher/cpio"
	"github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"
	"github.com/google/nftables"
	"github.com/pkg/errors"
	"github.com/vishvananda/netlink"
	"go.uber.org/zap"

	"github.com/outofforest/cloudless/pkg/eye/metrics"
	"github.com/outofforest/cloudless/pkg/host/firewall"
	"github.com/outofforest/cloudless/pkg/host/zombie"
	"github.com/outofforest/cloudless/pkg/kernel"
	"github.com/outofforest/cloudless/pkg/mount"
	"github.com/outofforest/cloudless/pkg/tcontext"
	"github.com/outofforest/cloudless/pkg/virt"
	"github.com/outofforest/cloudless/pkg/wait"
	"github.com/outofforest/libexec"
	"github.com/outofforest/logger"
	"github.com/outofforest/logger/remote"
	"github.com/outofforest/parallel"
)

const (
	// ContainerEnvVar is used to set container name.
	ContainerEnvVar = "CLOUDLESS_CONTAINER"

	btrfsFilesystem = "btrfs"
	// https://btrfs.readthedocs.io/en/latest/Administration.html#btrfs-specific-mount-options
	btrfsOptions = "commit=1,flushoncommit"

	qemuSocket = "/var/run/libvirt/virtqemud-sock"
)

var (
	// ErrPower is the root error for power off and reboot.
	ErrPower = errors.New("power")

	// ErrPowerOff means that host should be powered off.
	ErrPowerOff = errors.Wrap(ErrPower, "power off requested")

	// ErrReboot means that host should be rebooted.
	ErrReboot = errors.Wrap(ErrPower, "reboot requested")

	// ErrNotThisHost is an indicator that spec is for different host.
	ErrNotThisHost = errors.New("not this host")

	// ErrHostFound is an indicator that this is the host matching the spec.
	ErrHostFound = errors.New("host found")

	virtPackages = []string{
		"libvirt-daemon-kvm",
		"qemu-kvm",
		"netcat",
	}

	//go:embed cloudless.repo
	cloudlessRepo []byte
)

// InterfaceConfig contains network interface configuration.
type InterfaceConfig struct {
	Name       string
	MasterName string
	MAC        net.HardwareAddr
	IPs        []net.IPNet
}

// VLANConfig contains vlan interface configuration.
type VLANConfig struct {
	Name       string
	ParentName string
	VLANID     int
	IPs        []net.IPNet
}

// ServiceConfig contains service configuration.
type ServiceConfig struct {
	Name   string
	TaskFn parallel.Task
}

func newPackageRepo() *packageRepo {
	return &packageRepo{
		packages: map[string]struct{}{},
	}
}

type packageRepo struct {
	packages map[string]struct{}
}

func (pr *packageRepo) Packages() []string {
	packages := make([]string, 0, len(pr.packages))
	for pkg := range pr.packages {
		packages = append(packages, pkg)
	}

	sort.Strings(packages)
	return packages
}

func (pr *packageRepo) Register(packages []string) {
	for _, pkg := range packages {
		pr.packages[pkg] = struct{}{}
	}
}

func newContainerImagesRepo() *containerImagesRepo {
	return &containerImagesRepo{
		images: map[string]struct{}{},
	}
}

type containerImagesRepo struct {
	images map[string]struct{}
}

func (cir *containerImagesRepo) ContainerImages() []string {
	images := make([]string, 0, len(cir.images))
	for pkg := range cir.images {
		images = append(images, pkg)
	}

	sort.Strings(images)
	return images
}

func (cir *containerImagesRepo) Register(images []string) {
	for _, image := range images {
		cir.images[image] = struct{}{}
	}
}

type (
	// PrepareFn is the function type used to register functions preparing host.
	PrepareFn func(ctx context.Context) error

	// PruneFn is the function type used to register functions saying if root directory should be pruned.
	PruneFn func() (bool, error)
)

// SealedConfiguration exposes information collected by the configurators.
type SealedConfiguration interface {
	MetricSets() []*metrics.Set
	Packages() []string
	ContainerImages() []string
	Hostname() string
	ContainerMirrors() []string
}

type mountConfig struct {
	Source   string
	Target   string
	Writable bool
}

type logLabels struct {
	Box string `json:"box"`
}

// Route defines static route.
type Route struct {
	Destination net.IPNet
	Gateway     net.IP
}

// Configuration allows service to configure the required host settings.
type Configuration struct {
	isContainer             bool
	hostOnly, containerOnly bool
	topConfig               *Configuration
	pkgRepo                 *packageRepo
	containerImagesRepo     *containerImagesRepo
	remoteLoggingConfig     remote.Config[logLabels]
	metricSets              []*metrics.Set

	requireIPForwarding bool
	requireInitramfs    bool
	requireVirt         bool
	kernelModules       []kernel.Module
	packages            []string
	hostname            string
	gateway             net.IP
	routes              []Route
	dnses               []net.IP
	hosts               map[string]net.IP
	yumMirrors          []string
	containerMirrors    []string
	networks            []InterfaceConfig
	bridges             []InterfaceConfig
	vlans               []VLANConfig
	firewallDrops       []net.IPNet
	firewallRules       []firewall.RuleSource
	hugePages           uint64
	prune               []PruneFn
	prepare             []PrepareFn
	services            []ServiceConfig
	mounts              []mountConfig
}

// NewSubconfiguration creates subconfiguration.
func NewSubconfiguration(c *Configuration) (*Configuration, func()) {
	c2 := &Configuration{
		topConfig:           c.topConfig,
		hostOnly:            c.hostOnly,
		containerOnly:       c.containerOnly,
		pkgRepo:             c.pkgRepo,
		containerImagesRepo: c.containerImagesRepo,
		hosts:               map[string]net.IP{},
	}
	return c2, func() {
		if c2.remoteLoggingConfig.URL != "" {
			c.RemoteLogging(c2.remoteLoggingConfig.URL)
		}
		c.RegisterMetrics(c2.metricSets...)
		if c2.requireIPForwarding {
			c.RequireIPForwarding()
		}
		if c2.requireInitramfs {
			c.RequireInitramfs()
		}
		if c2.requireVirt {
			c.RequireVirt()
		}
		c.RequireKernelModules(c2.kernelModules...)
		c.RequirePackages(c2.packages...)
		c.SetHostname(c2.hostname)
		if c2.gateway != nil {
			c.SetGateway(c2.gateway)
		}
		c.AddRoutes(c2.routes...)
		c.AddDNSes(c2.dnses...)
		c.AddYumMirrors(c2.yumMirrors...)
		c.AddContainerMirrors(c2.containerMirrors...)
		c.AddNetworks(c2.networks...)
		c.AddBridges(c2.bridges...)
		c.AddVLANs(c2.vlans...)
		c.AddFirewallDrops(c2.firewallDrops...)
		c.AddFirewallRules(c2.firewallRules...)
		c.AddHugePages(c2.hugePages)
		c.mounts = append(c.mounts, c2.mounts...)
		c.Prune(c2.prune...)
		c.Prepare(c2.prepare...)
		c.StartServices(c2.services...)

		for host, ip := range c2.hosts {
			c.AddHost(host, ip)
		}
	}
}

// Sealed gives access to information collected by configurators.
func (c *Configuration) Sealed() SealedConfiguration {
	return c.topConfig
}

// IsContainer informs if configurator is executed in the context of container.
func (c *Configuration) IsContainer() bool {
	return c.topConfig.isContainer
}

// HostOnly requires image to be run on host.
func (c *Configuration) HostOnly() {
	c.hostOnly = true
}

// ContainerOnly requires image to be run inside container.
func (c *Configuration) ContainerOnly() {
	c.containerOnly = true
}

// RemoteLogging configures remote logging.
func (c *Configuration) RemoteLogging(lokiURL string) {
	c.remoteLoggingConfig.URL = lokiURL
}

// MetricSets returns metric sets.
func (c *Configuration) MetricSets() []*metrics.Set {
	return c.topConfig.metricSets
}

// RegisterMetrics registers metric sets.
func (c *Configuration) RegisterMetrics(sets ...*metrics.Set) {
	c.metricSets = append(c.metricSets, sets...)
}

// RequireIPForwarding is called if host requires IP forwarding to be enabled.
func (c *Configuration) RequireIPForwarding() {
	c.requireIPForwarding = true
}

// RequireInitramfs is called if host requires initramfs to be generated.
func (c *Configuration) RequireInitramfs() {
	c.requireInitramfs = true
}

// RequireVirt is called if host requires virtualization services.
func (c *Configuration) RequireVirt() {
	c.requireVirt = true
	c.pkgRepo.Register(virtPackages)
}

// RequireKernelModules is called to load kernel modules.
func (c *Configuration) RequireKernelModules(kernelModules ...kernel.Module) {
	c.kernelModules = append(c.kernelModules, kernelModules...)
}

// Packages returns the list of packages configured for any host.
func (c *Configuration) Packages() []string {
	return c.pkgRepo.Packages()
}

// RequirePackages is called to install packages.
func (c *Configuration) RequirePackages(packages ...string) {
	c.pkgRepo.Register(packages)
	c.packages = append(c.packages, packages...)
}

// ContainerImages returns the list of container images required by any host.
func (c *Configuration) ContainerImages() []string {
	return c.containerImagesRepo.ContainerImages()
}

// RequireContainers is called to download container images.
func (c *Configuration) RequireContainers(images ...string) {
	c.containerImagesRepo.Register(images)
}

// Hostname returns hostname.
func (c *Configuration) Hostname() string {
	return c.hostname
}

// SetHostname sets hostname.
func (c *Configuration) SetHostname(hostname string) {
	c.hostname = hostname
}

// SetGateway sets gateway.
func (c *Configuration) SetGateway(gateway net.IP) {
	c.gateway = gateway
}

// AddRoutes adds static routes.
func (c *Configuration) AddRoutes(routes ...Route) {
	c.routes = append(c.routes, routes...)
}

// AddDNSes adds DNS servers.
func (c *Configuration) AddDNSes(dnses ...net.IP) {
	c.dnses = append(c.dnses, dnses...)
}

// AddHost adds host to IP mapping.
func (c *Configuration) AddHost(host string, ip net.IP) {
	c.hosts[host] = ip
}

// AddYumMirrors adds package repository mirrors.
func (c *Configuration) AddYumMirrors(mirrors ...string) {
	c.yumMirrors = append(c.yumMirrors, mirrors...)
}

// ContainerMirrors returns list of container image mirrors.
func (c *Configuration) ContainerMirrors() []string {
	return c.topConfig.containerMirrors
}

// AddContainerMirrors adds container image mirrors.
func (c *Configuration) AddContainerMirrors(mirrors ...string) {
	c.containerMirrors = append(c.containerMirrors, mirrors...)
}

// AddNetworks configures networks.
func (c *Configuration) AddNetworks(networks ...InterfaceConfig) {
	c.networks = append(c.networks, networks...)
}

// AddBridges configures bridges.
func (c *Configuration) AddBridges(bridges ...InterfaceConfig) {
	c.bridges = append(c.bridges, bridges...)
}

// AddVLANs configures vlans.
func (c *Configuration) AddVLANs(vlans ...VLANConfig) {
	c.vlans = append(c.vlans, vlans...)
}

// AddFirewallDrops add firewall drop config for networks.
func (c *Configuration) AddFirewallDrops(networks ...net.IPNet) {
	c.firewallDrops = append(c.firewallDrops, networks...)
}

// AddFirewallRules add firewall rules.
func (c *Configuration) AddFirewallRules(sources ...firewall.RuleSource) {
	c.firewallRules = append(c.firewallRules, sources...)
}

// AddHugePages adds number of hugepages to be allocated.
func (c *Configuration) AddHugePages(hugePages uint64) {
	c.hugePages += hugePages
}

// AddMount adds mount.
func (c *Configuration) AddMount(source, target string, writable bool) {
	c.mounts = append(c.mounts, mountConfig{
		Source:   source,
		Target:   target,
		Writable: writable,
	})
}

// Prune adds prune function to be called.
func (c *Configuration) Prune(prunes ...PruneFn) {
	c.prune = append(c.prune, prunes...)
}

// Prepare adds prepare function to be called.
func (c *Configuration) Prepare(prepares ...PrepareFn) {
	c.prepare = append(c.prepare, prepares...)
}

// StartServices configures services to be started on host.
func (c *Configuration) StartServices(services ...ServiceConfig) {
	c.services = append(c.services, services...)
}

// Configurator is the function called to collect host configuration.
type Configurator func(c *Configuration) error

// Run runs host.
//
//nolint:gocyclo
func Run(ctx context.Context, configurators ...Configurator) error {
	set := metrics.NewSet()
	cfg := &Configuration{
		isContainer:         IsContainer(),
		pkgRepo:             newPackageRepo(),
		containerImagesRepo: newContainerImagesRepo(),
		metricSets: []*metrics.Set{
			set,
		},
		hosts: map[string]net.IP{},
	}
	cfg.topConfig = cfg

	//nolint:nestif
	if cfg.isContainer {
		if cfg.hostOnly {
			return errors.New("image must be run on host")
		}

		if err := mount.ContainerRootPrepare(); err != nil {
			return err
		}

		// By closing stdin parent process signals that everything is prepared.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			return errors.WithStack(err)
		}
	} else {
		if cfg.containerOnly {
			return errors.New("image must be run inside container")
		}

		if err := mount.HostRoot(); err != nil {
			return err
		}
	}

	var hostFound bool
	for _, c := range configurators {
		err := c(cfg)
		switch {
		case err == nil:
		case errors.Is(err, ErrHostFound):
			if hostFound {
				return errors.New("host matches many configurations")
			}
			hostFound = true
		default:
			return err
		}
	}

	if !hostFound {
		return errors.New("host does not match the configuration")
	}

	for _, s := range cfg.metricSets {
		s.AddLabels(metrics.L("box", cfg.hostname))
	}
	// Time when box has been started.
	mStartTime := set.NewGauge("start_time")

	if !cfg.isContainer && len(cfg.prune) > 0 {
		return errors.New("pruning might be done only inside container")
	}
	if err := pruneRoot(cfg.prune); err != nil {
		return err
	}

	var sendLogsTask parallel.Task
	if cfg.remoteLoggingConfig.URL != "" {
		ctx, sendLogsTask = remote.WithRemote(ctx, cfg.remoteLoggingConfig)
	}
	ctx = logger.With(ctx, zap.String("box", cfg.hostname))

	mStartTime.Set(metrics.Time(time.Now()))

	err := parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		if sendLogsTask != nil {
			spawn("logSender", parallel.Fail, sendLogsTask)
		}
		spawn("", parallel.Fail, func(ctx context.Context) (retErr error) {
			defer func() {
				if err := unmount(); err != nil {
					retErr = err
				}
			}()

			//nolint:nestif
			if !cfg.isContainer {
				if cfg.requireVirt {
					setupVirt(cfg)
				}

				if cfg.requireInitramfs {
					if err := buildInitramfs(); err != nil {
						return err
					}
				}
				if err := removeOldRoot(); err != nil {
					return err
				}
				if err := ConfigureKernelModules(cfg.kernelModules); err != nil {
					return err
				}
			}
			if err := configureEnv(); err != nil {
				return err
			}

			if cfg.isContainer {
				if err := configureMounts(ctx, cfg.mounts); err != nil {
					return err
				}
				if err := mount.ContainerRoot(); err != nil {
					return err
				}
			}

			if err := configureResolver(cfg.hosts, cfg.dnses); err != nil {
				return err
			}
			if err := configureHostname(cfg.hostname); err != nil {
				return err
			}
			if err := configureIPv6(); err != nil {
				return err
			}
			if err := configureNetworks(cfg.networks); err != nil {
				return err
			}
			if err := configureBridges(cfg.bridges); err != nil {
				return err
			}
			if err := configureVLANs(cfg.vlans); err != nil {
				return err
			}
			if err := configureFirewall(cfg.firewallDrops, cfg.firewallRules); err != nil {
				return err
			}
			if err := configureGateway(cfg.gateway); err != nil {
				return err
			}
			if err := configureRoutes(cfg.routes); err != nil {
				return err
			}
			if err := configureMasters(cfg.networks, cfg.bridges); err != nil {
				return err
			}

			//nolint:nestif
			if !cfg.isContainer {
				if err := configureMounts(ctx, cfg.mounts); err != nil {
					return err
				}
				if err := installPackages(ctx, cfg.yumMirrors, cfg.packages); err != nil {
					return err
				}
				if cfg.requireVirt {
					if err := pruneVirt(); err != nil {
						return err
					}
				}
				if err := configureLimits(); err != nil {
					return err
				}
				if err := configureHugePages(cfg.hugePages); err != nil {
					return err
				}
			}

			if cfg.requireIPForwarding {
				if err := configureIPForwarding(); err != nil {
					return err
				}
			}
			if err := runPrepares(ctx, cfg.prepare); err != nil {
				return err
			}
			return runServices(ctx, cfg.services)
		})
		return nil
	})

	switch {
	case errors.Is(err, ErrPowerOff):
		return errors.WithStack(syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF))
	case errors.Is(err, ErrReboot):
		return errors.WithStack(syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART))
	default:
		return err
	}
}

// RunServices runs services.
func RunServices(ctx context.Context, configurators ...Configurator) error {
	cfg := &Configuration{
		isContainer:         IsContainer(),
		pkgRepo:             newPackageRepo(),
		containerImagesRepo: newContainerImagesRepo(),
		hosts:               map[string]net.IP{},
	}
	cfg.topConfig = cfg

	for _, c := range configurators {
		if err := c(cfg); err != nil {
			return err
		}
	}

	return runServices(ctx, cfg.services)
}

// ConfigureKernelModules loads kernel modules.
func ConfigureKernelModules(kernelModules []kernel.Module) error {
	for _, m := range kernelModules {
		if err := kernel.LoadModule(m); err != nil {
			return err
		}
	}
	return nil
}

func configureHostname(hostname string) error {
	if err := syscall.Sethostname([]byte(hostname)); err != nil {
		return errors.WithStack(err)
	}
	if err := os.Setenv("HOSTNAME", hostname); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(os.WriteFile("/etc/hostname", []byte(hostname+"\n"), 0o644))
}

func configureResolver(hosts map[string]net.IP, dns []net.IP) error {
	if err := os.MkdirAll("/etc", 0o755); err != nil {
		return errors.WithStack(err)
	}

	hostsF, err := os.OpenFile("/etc/hosts", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return errors.WithStack(err)
	}
	defer hostsF.Close()

	_, err = hostsF.WriteString(`127.0.0.1   localhost localhost.localdomain localhost4 localhost4.localdomain4
::1         localhost localhost.localdomain localhost6 localhost6.localdomain6
`)
	if err != nil {
		return errors.WithStack(err)
	}

	for host, ip := range hosts {
		if _, err := hostsF.WriteString(ip.String() + "   " + host + "\n"); err != nil {
			return errors.WithStack(err)
		}
	}

	f, err := os.OpenFile("/etc/resolv.conf", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return errors.WithStack(err)
	}
	defer f.Close()

	for _, d := range dns {
		if _, err := fmt.Fprintf(f, "nameserver %s\n", d); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func configureNetworks(networks []InterfaceConfig) error {
	if err := configureLoopback(); err != nil {
		return err
	}

	links, err := netlink.LinkList()
	if err != nil {
		return errors.WithStack(err)
	}

	for _, config := range networks {
		var found bool
		for _, l := range links {
			if bytes.Equal(config.MAC, l.Attrs().HardwareAddr) {
				if err := configureNetwork(l, config.Name, config.IPs); err != nil {
					return err
				}
				found = true
				break
			}
		}
		if !found {
			return errors.Errorf("link %s not found", config.MAC)
		}
	}

	return nil
}

func configureBridges(bridges []InterfaceConfig) error {
	for _, config := range bridges {
		bridge := &netlink.Bridge{
			LinkAttrs: netlink.LinkAttrs{
				Name:         config.Name,
				HardwareAddr: config.MAC,
			},
		}

		if err := netlink.LinkAdd(bridge); err != nil {
			return errors.WithStack(err)
		}

		l, err := netlink.LinkByName(config.Name)
		if err != nil {
			return errors.WithStack(err)
		}

		if err := configureNetwork(l, config.Name, config.IPs); err != nil {
			return err
		}
	}

	return nil
}

func configureVLANs(vlans []VLANConfig) error {
	for _, config := range vlans {
		parent, err := netlink.LinkByName(config.ParentName)
		if err != nil {
			return errors.WithStack(err)
		}

		vlan := &netlink.Vlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:        config.Name,
				ParentIndex: parent.Attrs().Index,
			},
			VlanId:       config.VLANID,
			VlanProtocol: netlink.VLAN_PROTOCOL_8021Q,
		}

		if err := netlink.LinkAdd(vlan); err != nil {
			return errors.WithStack(err)
		}

		l, err := netlink.LinkByName(config.Name)
		if err != nil {
			return errors.WithStack(err)
		}

		if err := configureNetwork(l, config.Name, config.IPs); err != nil {
			return err
		}
	}

	return nil
}

func configureMasters(networks, bridges []InterfaceConfig) error {
	for _, config := range append(append([]InterfaceConfig{}, networks...), bridges...) {
		if config.MasterName == "" {
			continue
		}
		masterLink, err := netlink.LinkByName(config.MasterName)
		if err != nil {
			return errors.WithStack(err)
		}

		slaveLink, err := netlink.LinkByName(config.Name)
		if err != nil {
			return errors.WithStack(err)
		}

		if err := netlink.LinkSetMaster(slaveLink, masterLink); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func configureLoopback() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return errors.WithStack(err)
	}
	if err := kernel.SetSysctl("net/ipv6/conf/lo/disable_ipv6", "1"); err != nil {
		return err
	}
	return errors.WithStack(netlink.LinkSetUp(lo))
}

func configureNetwork(l netlink.Link, name string, ips []net.IPNet) error {
	if l.Attrs().Name != name {
		if err := netlink.LinkSetName(l, name); err != nil {
			return errors.WithStack(err)
		}
	}
	if err := configureIPv6OnInterface(name); err != nil {
		return err
	}

	var ip6Found bool
	for _, ip := range ips {
		if len(ip.IP) == net.IPv6len {
			ip6Found = true
		}

		if err := netlink.AddrAdd(l, &netlink.Addr{
			IPNet: &ip,
		}); err != nil {
			return errors.WithStack(err)
		}
	}
	if err := netlink.LinkSetUp(l); err != nil {
		return errors.WithStack(err)
	}

	if !ip6Found {
		if err := kernel.SetSysctl(filepath.Join("net/ipv6/conf", name, "disable_ipv6"), "1"); err != nil {
			return err
		}
	}

	return nil
}

func configureGateway(gateway net.IP) error {
	if gateway == nil {
		return nil
	}

	links, err := netlink.LinkList()
	if err != nil {
		return errors.WithStack(err)
	}
	for _, l := range links {
		ips, err := netlink.AddrList(l, netlink.FAMILY_V4)
		if err != nil {
			return errors.WithStack(err)
		}
		for _, ip := range ips {
			if ip.Contains(gateway) {
				return errors.WithStack(netlink.RouteAdd(&netlink.Route{
					Scope:     netlink.SCOPE_UNIVERSE,
					LinkIndex: l.Attrs().Index,
					Gw:        gateway,
				}))
			}
		}
	}

	return errors.Errorf("no link found for gateway %q", gateway)
}

func configureRoutes(routes []Route) error {
	for _, r := range routes {
		if err := netlink.RouteAdd(&netlink.Route{
			Scope: netlink.SCOPE_UNIVERSE,
			Dst:   &r.Destination,
			Gw:    r.Gateway,
		}); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func configureIPv6OnInterface(lName string) error {
	if err := kernel.SetSysctl(filepath.Join("net/ipv6/conf", lName, "autoconf"), "0"); err != nil {
		return err
	}
	if err := kernel.SetSysctl(filepath.Join("net/ipv6/conf", lName, "accept_ra"), "0"); err != nil {
		return err
	}
	return kernel.SetSysctl(filepath.Join("net/ipv6/conf", lName, "addr_gen_mode"), "1")
}

func configureIPv6() error {
	if err := kernel.SetSysctl("net/ipv6/conf/default/addr_gen_mode", "1"); err != nil {
		return err
	}
	if err := kernel.SetSysctl("net/ipv6/conf/default/autoconf", "0"); err != nil {
		return err
	}
	if err := kernel.SetSysctl("net/ipv6/conf/default/accept_ra", "0"); err != nil {
		return err
	}
	if err := kernel.SetSysctl("net/ipv6/conf/all/addr_gen_mode", "1"); err != nil {
		return err
	}
	if err := kernel.SetSysctl("net/ipv6/conf/all/autoconf", "0"); err != nil {
		return err
	}
	return kernel.SetSysctl("net/ipv6/conf/all/accept_ra", "0")
}

func pruneRoot(prune []PruneFn) error {
	var doPrune bool
	for _, pf := range prune {
		var err error
		if doPrune, err = pf(); err != nil {
			return err
		}
		if doPrune {
			break
		}
	}
	if !doPrune {
		return nil
	}

	dir, err := os.Open(".")
	if err != nil {
		return errors.WithStack(err)
	}
	defer dir.Close()

	for {
		entries, err := dir.ReadDir(10)
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return nil
		default:
			return errors.WithStack(err)
		}

		for _, entry := range entries {
			if err := os.RemoveAll(entry.Name()); err != nil {
				return errors.WithStack(err)
			}
		}
	}
}

func runPrepares(ctx context.Context, prepare []PrepareFn) error {
	for _, p := range prepare {
		if err := p(ctx); err != nil {
			return err
		}
	}
	return nil
}

func runServices(ctx context.Context, services []ServiceConfig) error {
	if len(services) == 0 {
		return errors.New("no services defined")
	}

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		appTerminatedCh := make(chan struct{})
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGCHLD)

		spawn("zombie", parallel.Fail, func(ctx context.Context) error {
			return zombie.Run(ctx, sigCh, appTerminatedCh)
		})
		spawn("services", parallel.Exit, func(ctx context.Context) error {
			defer close(appTerminatedCh)

			return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
				for _, s := range services {
					spawn(s.Name, parallel.Fail, func(ctx context.Context) error {
						log := logger.Get(ctx)

						for {
							log.Info("Starting service.")

							err := s.TaskFn(ctx)
							switch {
							case ctx.Err() != nil || errors.Is(err, ErrPower):
								return err
							case err == nil:
								log.Info("Service quit.")
							default:
								log.Info("Service failed.", zap.Error(err))
							}

							select {
							case <-ctx.Done():
								return errors.WithStack(ctx.Err())
							case <-time.After(5 * time.Second):
							}
						}
					})
				}
				return nil
			})
		})

		return nil
	})
}

func configureEnv() error {
	for k, v := range map[string]string{
		"PATH": "/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin",
		"HOME": "/root",
		"USER": "root",
		"TERM": "xterm-256color",
	} {
		if err := os.Setenv(k, v); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func installPackages(ctx context.Context, repoMirrors, packages []string) error {
	if len(packages) == 0 {
		return nil
	}
	if len(repoMirrors) == 0 {
		return errors.New("no yum mirrors defined")
	}

	m := map[string]struct{}{}
	for _, p := range packages {
		m[p] = struct{}{}
	}

	pkgs := make([]string, 0, len(m))
	for p := range m {
		pkgs = append(pkgs, p)
	}

	sort.Strings(pkgs)

	if err := os.WriteFile("/etc/yum.repos.d/cloudless.mirrors",
		[]byte(strings.Join(repoMirrors, "\n")), 0o600); err != nil {
		return errors.WithStack(err)
	}
	if err := os.WriteFile("/etc/yum.repos.d/cloudless.repo", cloudlessRepo, 0o600); err != nil {
		return errors.WithStack(err)
	}

	if err := wait.HTTP(ctx, repoMirrors...); err != nil {
		return err
	}

	// TODO (wojciech): One day I will write an rpm package manager in go.
	return libexec.Exec(ctx, exec.Command("dnf", append(
		[]string{
			"install", "-y",
			"--setopt=keepcache=False",
			"--setopt=install_weak_deps=False",
			"--repo=cloudless",
		}, pkgs...)...))
}

func configureIPForwarding() error {
	if err := kernel.SetSysctl("net/ipv4/conf/all/forwarding", "1"); err != nil {
		return err
	}
	return errors.WithStack(kernel.SetSysctl("net/ipv6/conf/all/forwarding", "1"))
}

func buildInitramfs() error {
	if err := os.MkdirAll("/boot", 0o555); err != nil {
		return errors.WithStack(err)
	}
	dF, err := os.OpenFile("/boot/initramfs", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.WithStack(err)
	}
	defer dF.Close()

	cW := gzip.NewWriter(dF)
	defer cW.Close()

	w := cpio.NewWriter(cW)
	defer w.Close()

	if err := addFile(w, 0o600, "/oldroot/distro.tar"); err != nil {
		return err
	}
	return addFile(w, 0o700, "/oldroot/init")
}

func addFile(w *cpio.Writer, mode cpio.FileMode, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return errors.WithStack(err)
	}
	defer f.Close()

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return errors.WithStack(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return errors.WithStack(err)
	}

	if err := w.WriteHeader(&cpio.Header{
		Name: filepath.Base(file),
		Size: size,
		Mode: mode,
	}); err != nil {
		return errors.WithStack(err)
	}

	_, err = io.Copy(w, f)
	return errors.WithStack(err)
}

func removeOldRoot() error {
	items, err := os.ReadDir("/oldroot")
	if err != nil {
		return errors.WithStack(err)
	}
	for _, item := range items {
		if err := os.RemoveAll(filepath.Join("/oldroot", item.Name())); err != nil {
			return errors.WithStack(err)
		}
	}
	if err := syscall.Unmount("/oldroot", 0); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(os.RemoveAll("/oldroot"))
}

func configureFirewall(drops []net.IPNet, sources []firewall.RuleSource) error {
	chains, err := firewall.EnsureChains()
	if err != nil {
		return err
	}

	conn := &nftables.Conn{}

	// Drops must be applied first so there is no window where intruder might access services.
	for _, d := range drops {
		ip1, ip2, err := nftables.NetFirstAndLastIP(d.String())
		if err != nil {
			return errors.WithStack(err)
		}
		ip1 = ip1.To4()
		ip2 = ip2.To4()
		if ip1 == nil || ip2 == nil {
			return errors.New("invalid IPv4 network")
		}

		addr, ok := netip.AddrFromSlice(ip2)
		if !ok {
			return errors.New("invalid IPv4 address")
		}

		elements := []nftables.SetElement{{Key: ip1}, {}}[:1]
		// There is no next address after 255.255.255.255.
		if end := addr.Next(); end.IsValid() {
			elements = append(elements, nftables.SetElement{Key: end.AsSlice(), IntervalEnd: true})
		}

		if err := conn.SetAddElements(chains.V4Drop, elements); err != nil {
			return errors.WithStack(err)
		}
		if err := conn.Flush(); err != nil {
			return errors.WithStack(err)
		}
	}

	for _, s := range sources {
		rules, err := s(chains)
		if err != nil {
			return err
		}
		for _, r := range rules {
			r.Table = r.Chain.Table
			conn.AddRule(r)
		}
		if err := conn.Flush(); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

func configureLimits() error {
	if err := os.MkdirAll("/etc/security", 0o755); err != nil {
		return errors.WithStack(err)
	}

	limitsF, err := os.OpenFile("/etc/security/limits.conf", os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return errors.WithStack(err)
	}
	defer limitsF.Close()

	_, err = limitsF.WriteString("\n* soft memlock unlimited\n* hard memlock unlimited\n")
	return errors.WithStack(err)
}

func configureHugePages(hugePages uint64) error {
	if hugePages == 0 {
		return nil
	}

	return errors.WithStack(os.WriteFile("/proc/sys/vm/nr_hugepages",
		[]byte(strconv.FormatUint(hugePages, 10)), 0o644))
}

func configureMounts(ctx context.Context, mounts []mountConfig) error {
	for _, m := range mounts {
		info, err := os.Stat(m.Source)
		if err != nil {
			if err := os.MkdirAll(m.Source, 0o700); err != nil {
				return errors.WithStack(err)
			}
			var err error
			info, err = os.Stat(m.Source)
			if err != nil {
				return errors.WithStack(err)
			}
		}

		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			isBlockDev := stat.Mode&syscall.S_IFBLK == syscall.S_IFBLK
			if isBlockDev {
				if err := mountBlockDevice(ctx, m); err != nil {
					return err
				}
				continue
			}
		}

		if info.IsDir() {
			if err := mountDir(m); err != nil {
				return err
			}
			continue
		}

		if err := mountFile(m, info.Mode()); err != nil {
			return err
		}
	}

	return nil
}

const (
	bindFlags     uintptr = syscall.MS_BIND | syscall.MS_PRIVATE
	readOnlyFlags uintptr = syscall.MS_REMOUNT | syscall.MS_RDONLY
)

func mountBlockDevice(ctx context.Context, m mountConfig) error {
	const mkfsExe = "mkfs.btrfs"

	if err := os.MkdirAll(m.Target, 0o700); err != nil {
		return errors.WithStack(err)
	}

	//nolint:nestif
	if err := syscall.Mount(m.Source, m.Target, btrfsFilesystem, 0, btrfsOptions); err != nil {
		if _, ok := os.LookupEnv(mkfsExe); !ok {
			if err := libexec.Exec(ctx, exec.Command("dnf", append([]string{
				"install", "-y",
				"--setopt=keepcache=False",
				"--setopt=install_weak_deps=False",
			}, "btrfs-progs")...,
			)); err != nil {
				return errors.WithStack(err)
			}
		}

		// Create btrfs filesystem if it doesn't exist there.
		if err := libexec.Exec(ctx, exec.Command(mkfsExe, m.Source)); err != nil {
			return err
		}

		if err := syscall.Mount(m.Source, m.Target, btrfsFilesystem, 0, btrfsOptions); err != nil {
			return errors.WithStack(err)
		}
	}
	if !m.Writable {
		if err := syscall.Mount(m.Source, m.Target, btrfsFilesystem, readOnlyFlags, ""); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func mountDir(m mountConfig) error {
	if err := os.MkdirAll(m.Target, 0o700); err != nil {
		return errors.WithStack(err)
	}

	if err := syscall.Mount(m.Source, m.Target, "", bindFlags, ""); err != nil {
		return errors.WithStack(err)
	}

	if !m.Writable {
		if err := syscall.Mount(m.Source, m.Target, "", bindFlags|readOnlyFlags, ""); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func mountFile(m mountConfig, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(m.Target), 0o700); err != nil {
		return errors.WithStack(err)
	}

	err := func() error {
		f, err := os.OpenFile(m.Target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if err != nil {
			if os.IsExist(err) {
				return nil
			}
			return errors.WithStack(err)
		}
		return errors.WithStack(f.Close())
	}()
	if err != nil {
		return err
	}

	if err := syscall.Mount(m.Source, m.Target, "", bindFlags, ""); err != nil {
		return errors.WithStack(err)
	}

	if !m.Writable {
		if err := syscall.Mount(m.Source, m.Target, "", bindFlags|readOnlyFlags, ""); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

func setupVirt(c *Configuration) {
	c.RequirePackages(virtPackages...)
	c.StartServices(ServiceConfig{
		Name: "virt",
		TaskFn: func(ctx context.Context) error {
			configF, err := os.OpenFile("/etc/libvirt/qemu.conf", os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				return errors.WithStack(err)
			}
			defer configF.Close()

			if _, err := configF.WriteString("\nuser = \"root\"\ngroup = \"root\"\n"); err != nil {
				return errors.WithStack(err)
			}

			ctxDaemonsCh := make(chan func(), 1)
			return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
				spawn("supervisor", parallel.Fail, func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return errors.WithStack(ctx.Err())
					case cancel := <-ctxDaemonsCh:
						defer cancel()
					}

					<-ctx.Done()

					if err := stopVMs(tcontext.Reopen(ctx)); err != nil {
						return err
					}

					return errors.WithStack(ctx.Err())
				})
				spawn("daemons", parallel.Fail, func(ctx context.Context) error {
					ctx, cancel := context.WithCancel(tcontext.Reopen(ctx))
					ctxDaemonsCh <- cancel
					return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
						// Available services: "virtqemud", "virtlogd", "virtstoraged", "virtnetworkd", "virtnodedevd"
						for _, c := range []string{"virtqemud", "virtlogd"} {
							spawn(c, parallel.Fail, func(ctx context.Context) error {
								return libexec.Exec(ctx, exec.Command(filepath.Join("/usr/sbin", c)))
							})
						}

						return nil
					})
				})

				return nil
			})
		},
	})
}

func pruneVirt() error {
	return errors.WithStack(filepath.WalkDir("/etc/libvirt/qemu", func(path string, d os.DirEntry, err error) error {
		if !d.IsDir() {
			return os.Remove(path)
		}
		return nil
	}))
}

// IsContainer checks if we are inside container.
func IsContainer() bool {
	return os.Getenv(ContainerEnvVar) != ""
}

func unmount() error {
	mountsRaw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return errors.Wrap(err, "reading /proc/mounts failed")
	}

	mounts := []string{}
	for mount := range strings.SplitSeq(string(mountsRaw), "\n") {
		props := strings.SplitN(mount, " ", 3)
		if len(props) < 2 {
			// last empty line
			break
		}
		mountPoint := props[1]

		// Managed by vmlinuz.
		if mountPoint != "/" {
			mounts = append(mounts, mountPoint)
		}
	}

	// Thanks to this trick shorter strings, come first.
	// If we unmount from the end of the slice, it is guaranteed that child mounts are unmounted before parents.
	sort.Strings(mounts)

	for _, m := range slices.Backward(mounts) {
		if err := syscall.Unmount(m, 0); err != nil {
			return errors.Wrapf(err, "unmounting failed: %s", m)
		}
	}

	return nil
}

func stopVMs(ctx context.Context) error {
	lv := libvirt.NewWithDialer(dialers.NewLocal(dialers.WithSocket(qemuSocket)))
	defer func() {
		_ = lv.Disconnect()
	}()

	if err := lv.Connect(); err != nil {
		return errors.WithStack(err)
	}

	return virt.DestroyVMs(ctx, lv, nil)
}
