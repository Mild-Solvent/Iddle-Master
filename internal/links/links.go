// Package links finds the network adapters ("strands") a download can use and
// builds dialers that pin every connection to one adapter.
package links

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"
)

// Link is one network adapter with an IPv4 address that can reach the internet.
type Link struct {
	Name  string `json:"name"`
	Index int    `json:"index"`
	IP    string `json:"ip"`
}

func (l Link) String() string { return fmt.Sprintf("%s (%s)", l.Name, l.IP) }

// Adapters that carry an IP but are not a way out to the internet.
var skipNames = []string{
	"loopback", "vethernet", "virtualbox", "vmware", "hyper-v", "tailscale",
	"zerotier", "wsl", "docker", "npcap", "bluetooth", "teredo", "isatap",
}

// List returns the adapters that are up and have a routable IPv4 address.
// ROPEWALK_LINKS="Name=IP,Name=IP" replaces the list (for tests and demos).
func List() ([]Link, error) {
	if v := os.Getenv("ROPEWALK_LINKS"); v != "" {
		var out []Link
		for i, p := range strings.Split(v, ",") {
			name, ip, _ := strings.Cut(p, "=")
			out = append(out, Link{Name: strings.TrimSpace(name), IP: strings.TrimSpace(ip)})
			_ = i
		}
		return out, nil
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []Link
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		if skipped(it.Name) {
			continue
		}
		addrs, err := it.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, Link{Name: it.Name, Index: it.Index, IP: ip4.String()})
			break // one address per adapter is enough
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out, nil
}

func skipped(name string) bool {
	n := strings.ToLower(name)
	for _, s := range skipNames {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// Select picks links by name or IP. An empty list means all of them.
func Select(all []Link, want []string) ([]Link, error) {
	if len(want) == 0 {
		return all, nil
	}
	var out []Link
	for _, w := range want {
		w = strings.TrimSpace(w)
		found := false
		for _, l := range all {
			if strings.EqualFold(l.Name, w) || l.IP == w {
				out = append(out, l)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("no adapter called %q (see `ropewalk links`)", w)
		}
	}
	return out, nil
}

// Dialer returns a dialer whose connections leave through this link only:
// the socket is bound to the adapter's address and, on Windows, also pinned to
// the adapter index with IP_UNICAST_IF so the routing table cannot move it.
func (l Link) Dialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		LocalAddr: &net.TCPAddr{IP: net.ParseIP(l.IP)},
		Control:   pinControl(l.Index),
	}
}

// DialContext dials IPv4 TCP through this link.
func (l Link) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	return l.Dialer().DialContext(ctx, "tcp4", addr)
}
