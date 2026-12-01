package transport

import (
	"net"
	"sort"
	"strings"
)

// Virtual adapters (v1.22.2). VMware's NAT and host-only adapters, VirtualBox
// host-only, Hyper-V / WSL / Docker switches and similar only reach virtual
// machines on this computer, yet ICE offers them as host candidates. Two
// ends that both have one (or one computer connecting to itself) can then
// pair over it: the reliable stream copes, but video datagrams through the
// virtual switch get lost and the picture stays black. Like libwebrtc
// (which ignores "VMnet" adapters) the P2P agent skips them by default;
// [network] p2p_skip_virtual = no keeps them, p2p_use_nics keeps chosen
// ones and p2p_skip_nics skips more.

// virtualNICWords match an adapter's name or description (lower case).
// Guest-side adapters inside a VM ("vmxnet3", "Hyper-V Network Adapter",
// "Intel PRO/1000") do not match: they are that machine's real network.
var virtualNICWords = []string{
	"vmnet",                    // VMware: "VMware Network Adapter VMnet8"
	"virtualbox host-only",     // VirtualBox
	"vboxnet",                  // VirtualBox (Linux / macOS)
	"hyper-v virtual ethernet", // Hyper-V switches on the host, WSL, Docker Desktop
	"vethernet",                // their default name: "vEthernet (WSL)"
	"docker",
	"npcap loopback",
	"parallels",
}

// tunnelNICWords are VPN / overlay adapters. They are skipped even with a
// default gateway: ZeroTier and VPN clients often install one, and a path
// through them is not the direct path P2P is for.
var tunnelNICWords = []string{
	"vnic",     // VPN clients: "Sangfor aTrust VNIC"
	"zerotier", // "ZeroTier One [id]" / "ZeroTier Virtual Port"
}

// fakeIPNet is the benchmark range (198.18.0.0/15) proxy software puts its
// TUN adapter in (Clash / mihomo / sing-box fake-ip). It never reaches the
// peer directly.
var fakeIPNet = &net.IPNet{IP: net.IPv4(198, 18, 0, 0).To4(), Mask: net.CIDRMask(15, 32)}

// nicInfo is what the OS says about one adapter beyond its name.
type nicInfo struct {
	desc    string
	gateway bool // has a default gateway: it carries real traffic
}

// splitNICList parses "a, b; c" into lower-case words.
func splitNICList(s []string) []string {
	var out []string
	for _, v := range s {
		for _, w := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' }) {
			if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
				out = append(out, w)
			}
		}
	}
	return out
}

func containsAny(text string, words []string) bool {
	for _, w := range words {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// skipNIC decides one adapter. use wins over skip; a virtual adapter with a
// default gateway (a Hyper-V external switch carries the host's own LAN) is
// kept, a VPN / overlay adapter is not.
func skipNIC(cfg Config, name string, info nicInfo) bool {
	text := strings.ToLower(name + " " + info.desc)
	if containsAny(text, splitNICList(cfg.UseNICs)) {
		return false
	}
	if containsAny(text, splitNICList(cfg.SkipNICs)) {
		return true
	}
	if cfg.AllowVirtualNICs {
		return false
	}
	if containsAny(text, tunnelNICWords) {
		return true
	}
	return !info.gateway && containsAny(text, virtualNICWords)
}

// nicFilters returns the ICE interface and IP filters for cfg and the
// adapters they skip (for the log), sorted.
func nicFilters(cfg Config) (func(string) bool, func(net.IP) bool, []string) {
	ifaces, _ := net.Interfaces()
	infos := adapterInfo()
	skip := map[string]bool{}
	var names []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if skipNIC(cfg, ifc.Name, infos[ifc.Index]) {
			skip[ifc.Name] = true
			names = append(names, ifc.Name)
		}
	}
	sort.Strings(names)
	ifaceFilter := func(name string) bool { return !skip[name] }
	ipFilter := func(ip net.IP) bool {
		if cfg.AllowVirtualNICs {
			return true
		}
		return !fakeIPNet.Contains(ip)
	}
	return ifaceFilter, ipFilter, names
}

// NICSummary lists the adapters (up, not loopback) the P2P agent uses and
// skips under cfg, for the startup log.
func NICSummary(cfg Config) (used, skipped []string) {
	ifaces, _ := net.Interfaces()
	infos := adapterInfo()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if skipNIC(cfg, ifc.Name, infos[ifc.Index]) {
			skipped = append(skipped, ifc.Name)
		} else {
			used = append(used, ifc.Name)
		}
	}
	sort.Strings(used)
	sort.Strings(skipped)
	return used, skipped
}
