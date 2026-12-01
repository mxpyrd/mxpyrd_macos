package transport

import (
	"net"
	"testing"
)

func TestSkipNIC(t *testing.T) {
	def := Config{}
	cases := []struct {
		cfg  Config
		name string
		info nicInfo
		skip bool
	}{
		{def, "VMware Network Adapter VMnet8", nicInfo{desc: "VMware Virtual Ethernet Adapter for VMnet8"}, true},
		{def, "以太网 3", nicInfo{desc: "VMware Virtual Ethernet Adapter for VMnet1"}, true}, // renamed
		{def, "以太网", nicInfo{desc: "Realtek PCIe GbE Family Controller", gateway: true}, false},
		{def, "Ethernet0", nicInfo{desc: "vmxnet3 Ethernet Adapter", gateway: true}, false}, // inside a VM
		{def, "vEthernet (WSL)", nicInfo{desc: "Hyper-V Virtual Ethernet Adapter"}, true},
		{def, "vEthernet (External)", nicInfo{desc: "Hyper-V Virtual Ethernet Adapter", gateway: true}, false},
		{def, "VirtualBox Host-Only Network", nicInfo{desc: "VirtualBox Host-Only Ethernet Adapter"}, true},
		{def, "ZeroTier One [abc]", nicInfo{desc: "ZeroTier Virtual Port"}, true},
		{def, "ZeroTier One [abc]", nicInfo{desc: "ZeroTier Virtual Port", gateway: true}, true},
		{def, "本地连接", nicInfo{desc: "Sangfor aTrust VNIC", gateway: true}, true},
		{Config{UseNICs: []string{"zerotier"}}, "ZeroTier One [abc]", nicInfo{desc: "ZeroTier Virtual Port"}, false},
		{def, "vboxnet0", nicInfo{}, true},
		{Config{AllowVirtualNICs: true}, "VMware Network Adapter VMnet8", nicInfo{}, false},
		{Config{UseNICs: []string{"VMnet8"}}, "VMware Network Adapter VMnet8", nicInfo{}, false},
		{Config{UseNICs: []string{"vmnet8"}}, "VMware Network Adapter VMnet1", nicInfo{}, true},
		{Config{SkipNICs: []string{"zerotier, tailscale"}}, "ZeroTier One [abc]", nicInfo{}, true},
		{Config{SkipNICs: []string{"以太网 2"}}, "以太网 2", nicInfo{gateway: true}, true},
	}
	for _, c := range cases {
		if got := skipNIC(c.cfg, c.name, c.info); got != c.skip {
			t.Errorf("%q %+v (cfg %+v): skip = %v, want %v", c.name, c.info, c.cfg, got, c.skip)
		}
	}
}

func TestFakeIPFilter(t *testing.T) {
	_, ipf, _ := nicFilters(Config{})
	if ipf(net.ParseIP("198.18.0.1")) || ipf(net.ParseIP("198.19.255.1")) {
		t.Fatal("fake-ip TUN address offered")
	}
	if !ipf(net.ParseIP("192.168.1.5")) || !ipf(net.ParseIP("198.20.0.1")) {
		t.Fatal("normal address filtered")
	}
	_, ipf, _ = nicFilters(Config{AllowVirtualNICs: true})
	if !ipf(net.ParseIP("198.18.0.1")) {
		t.Fatal("AllowVirtualNICs should keep 198.18/15")
	}
}
