//go:build windows

package main

// Network: adapters going up and down (Wi-Fi, Ethernet, VPN), IP address
// changes, the Wi-Fi network's name, which programs connect where (each
// program + address + port is logged once a day), and programs that start
// listening for incoming connections.

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetExtendedTcpTable = modIphlpapi.NewProc("GetExtendedTcpTable")
	procWlanOpenHandle      = modWlanapi.NewProc("WlanOpenHandle")
	procWlanEnumInterfaces  = modWlanapi.NewProc("WlanEnumInterfaces")
	procWlanQueryInterface  = modWlanapi.NewProc("WlanQueryInterface")
	procWlanFreeMemory      = modWlanapi.NewProc("WlanFreeMemory")
)

var vpnName = regexp.MustCompile(`(?i)(vpn|tap|tun|wireguard|wg\d|nordlynx|proton|openvpn|tailscale|zerotier|anyconnect|forti|globalprotect|mullvad|express|surfshark|pangp|cisco)`)

type adapter struct {
	name string
	ips  []string
}

type netMon struct {
	a        *agent
	first    bool
	adapters map[string]adapter
	wlan     uintptr
	ssid     string
	seenDay  string
	seen     map[string]bool
	listen   map[string]bool
	names    sync.Map // ip -> host name
	tick     int
	bursts   map[string]*connBurst // per program: new connections this minute
}

// connBurst keeps a program that opens lots of new connections at once (an
// app full of ads, a game launcher) from flooding the log: after the first
// burstLimit in a minute, the rest go into one summary line.
type connBurst struct {
	start  time.Time
	label  string
	path   string
	bg     bool
	n      int
	extra  []string
	nExtra int
}

const (
	burstLimit  = 12
	burstWindow = time.Minute
)

func startNetMon(a *agent) {
	m := &netMon{a: a, adapters: map[string]adapter{}, seen: map[string]bool{}, listen: map[string]bool{}, bursts: map[string]*connBurst{}}
	a.every("network", 5*time.Second, m.poll)
	a.ok("network")
}

func (m *netMon) poll() {
	if !m.a.on("network") {
		return
	}
	baseline := !m.first
	m.first = true
	m.adaptersPoll(baseline)
	m.connections(baseline)
}

func (m *netMon) adaptersPoll(baseline bool) {
	ifs, err := net.Interfaces()
	if err != nil {
		return
	}
	cur := map[string]adapter{}
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagRunning == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		var ips []string
		for _, ad := range addrs {
			ipn, ok := ad.(*net.IPNet)
			if !ok || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsLoopback() {
				continue
			}
			ips = append(ips, ipn.IP.String())
		}
		if len(ips) == 0 {
			continue
		}
		sort.Strings(ips)
		cur[i.Name] = adapter{i.Name, ips}
	}
	ssid := m.wifiName()
	if !baseline {
		for name, ad := range cur {
			old, was := m.adapters[name]
			bg := strings.HasPrefix(strings.ToLower(name), "vethernet") // Hyper-V/WSL switches
			switch {
			case !was:
				ev := pcEv{Event: "NetworkUp", Cat: "network", App: name, Bg: bg, Data: map[string]any{"adapter": name, "ips": ad.ips}}
				ev.Text = fmt.Sprintf("Connected: %s (%s)", name, strings.Join(ad.ips, ", "))
				if vpnName.MatchString(name) {
					ev.Event, ev.Text = "VPNConnected", fmt.Sprintf("VPN connected: %s (%s)", name, strings.Join(ad.ips, ", "))
				} else if isWifi(name) && ssid != "" {
					ev.Text = fmt.Sprintf("Connected to Wi-Fi %q (%s)", ssid, strings.Join(ad.ips, ", "))
					ev.Data["wifi"] = ssid
				}
				m.a.emit("network", ev)
			case strings.Join(old.ips, ",") != strings.Join(ad.ips, ","):
				m.a.emit("network", pcEv{Event: "IPChanged", Cat: "network", App: name, Bg: bg,
					Text: fmt.Sprintf("IP address changed on %s: %s → %s", name, strings.Join(old.ips, ", "), strings.Join(ad.ips, ", ")),
					Data: map[string]any{"adapter": name, "old": old.ips, "new": ad.ips}})
			}
		}
		for name := range m.adapters {
			if _, ok := cur[name]; ok {
				continue
			}
			ev := pcEv{Event: "NetworkDown", Cat: "network", App: name, Text: "Disconnected: " + name, Bg: strings.HasPrefix(strings.ToLower(name), "vethernet")}
			if vpnName.MatchString(name) {
				ev.Event, ev.Text = "VPNDisconnected", "VPN disconnected: "+name
			} else if isWifi(name) && m.ssid != "" {
				ev.Text = fmt.Sprintf("Disconnected from Wi-Fi %q", m.ssid)
			}
			m.a.emit("network", ev)
		}
		// Switched Wi-Fi networks without the adapter going down.
		if ssid != "" && m.ssid != "" && ssid != m.ssid {
			m.a.emit("network", pcEv{Event: "WifiChanged", Cat: "network", App: "Wi-Fi", Text: fmt.Sprintf("Switched Wi-Fi from %q to %q", m.ssid, ssid)})
		}
	}
	m.adapters = cur
	m.ssid = ssid
}

func isWifi(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "wi-fi") || strings.Contains(n, "wifi") || strings.Contains(n, "wlan") || strings.Contains(n, "wireless")
}

// wifiName returns the connected Wi-Fi network's profile name (usually the
// network name). Recent Windows versions may hide it from apps without
// location permission; then it's empty.
func (m *netMon) wifiName() string {
	if m.wlan == 0 {
		var ver uint32
		if procWlanOpenHandle.Find() != nil {
			return ""
		}
		if r, _, _ := procWlanOpenHandle.Call(2, 0, uintptr(unsafe.Pointer(&ver)), uintptr(unsafe.Pointer(&m.wlan))); r != 0 {
			m.wlan = 0
			return ""
		}
	}
	var list uintptr
	if r, _, _ := procWlanEnumInterfaces.Call(m.wlan, 0, uintptr(unsafe.Pointer(&list))); r != 0 || list == 0 {
		return ""
	}
	defer procWlanFreeMemory.Call(list)
	n := *(*uint32)(osPtr(list, 0))
	const itemSize = 16 + 512 + 4 // GUID, description [256]WCHAR, state
	for i := uint32(0); i < n && i < 8; i++ {
		item := list + 8 + uintptr(i)*itemSize
		state := *(*uint32)(osPtr(item, 16+512))
		if state != 1 { // wlan_interface_state_connected
			continue
		}
		guid := (*windows.GUID)(osPtr(item, 0))
		var size uint32
		var data uintptr
		r, _, _ := procWlanQueryInterface.Call(m.wlan, uintptr(unsafe.Pointer(guid)), 7, 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&data)), 0)
		if r != 0 || data == 0 {
			continue
		}
		// WLAN_CONNECTION_ATTRIBUTES: state, mode, strProfileName[256], then
		// association attributes starting with DOT11_SSID {length, ssid[32]}.
		profile := utf16At(osPtr(data, 8), 256)
		ssidLen := *(*uint32)(osPtr(data, 8+512))
		var ssid string
		if ssidLen > 0 && ssidLen <= 32 {
			ssid = string(unsafe.Slice((*byte)(osPtr(data, 8+512+4)), ssidLen))
		}
		procWlanFreeMemory.Call(data)
		if s := firstNonEmpty(ssid, profile); s != "" {
			return s
		}
	}
	return ""
}

// ---------------------------------------------------------------- connections

type tcpConn struct {
	local, remote net.IP
	lport, rport  uint16
	state         uint32
	pid           uint32
}

const (
	tcpListen      = 2
	tcpEstablished = 5
)

func tcpTable(family uint32) []tcpConn {
	var size uint32
	procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, uintptr(family), 5, 0) // TCP_TABLE_OWNER_PID_ALL
	if size == 0 {
		return nil
	}
	buf := make([]byte, size+4096)
	size = uint32(len(buf))
	if r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, uintptr(family), 5, 0); r != 0 {
		return nil
	}
	n := binary.LittleEndian.Uint32(buf)
	var out []tcpConn
	port := func(v uint32) uint16 { return uint16(v>>8&0xff | v<<8&0xff00) }
	if family == windows.AF_INET {
		const row = 24
		for i := uint32(0); i < n && 4+int(i+1)*row <= len(buf); i++ {
			b := buf[4+int(i)*row:]
			out = append(out, tcpConn{
				state: binary.LittleEndian.Uint32(b[0:]),
				local: net.IP(append([]byte(nil), b[4:8]...)), lport: port(binary.LittleEndian.Uint32(b[8:])),
				remote: net.IP(append([]byte(nil), b[12:16]...)), rport: port(binary.LittleEndian.Uint32(b[16:])),
				pid: binary.LittleEndian.Uint32(b[20:]),
			})
		}
	} else {
		const row = 56
		for i := uint32(0); i < n && 4+int(i+1)*row <= len(buf); i++ {
			b := buf[4+int(i)*row:]
			out = append(out, tcpConn{
				local: net.IP(append([]byte(nil), b[0:16]...)), lport: port(binary.LittleEndian.Uint32(b[20:])),
				remote: net.IP(append([]byte(nil), b[24:40]...)), rport: port(binary.LittleEndian.Uint32(b[44:])),
				state: binary.LittleEndian.Uint32(b[48:]), pid: binary.LittleEndian.Uint32(b[52:]),
			})
		}
	}
	return out
}

func (m *netMon) connections(baseline bool) {
	day := time.Now().Format("2006-01-02")
	if day != m.seenDay || len(m.seen) > 50000 {
		m.seenDay, m.seen = day, map[string]bool{}
	}
	m.flushBursts(false)
	conns := append(tcpTable(windows.AF_INET), tcpTable(windows.AF_INET6)...)
	listening := map[string]bool{}
	for _, c := range conns {
		p := procByPID(c.pid)
		pname, label, path := fmt.Sprintf("pid %d", c.pid), fmt.Sprintf("pid %d", c.pid), ""
		if p != nil {
			pname, label, path = p.name, p.label(), p.path
		}
		switch c.state {
		case tcpListen:
			key := fmt.Sprintf("%s|%d", pname, c.lport)
			listening[key] = true
			if baseline || m.listen[key] || c.pid <= 4 {
				continue
			}
			who := "this PC only"
			if c.local.IsUnspecified() {
				who = "other computers too"
			} else if !c.local.IsLoopback() {
				who = c.local.String()
			}
			m.a.emit("network", pcEv{Event: "Listening", Cat: "network", App: label, Path: path,
				Text: fmt.Sprintf("%s started listening on port %d (%s)", label, c.lport, who),
				Bg:   p != nil && p.bg, Data: map[string]any{"port": c.lport, "address": c.local.String(), "pid": c.pid, "exe": pname}})
		case tcpEstablished:
			if c.remote.IsLoopback() || c.remote.IsUnspecified() {
				continue
			}
			key := fmt.Sprintf("%s|%s|%d", pname, c.remote, c.rport)
			if m.seen[key] {
				continue
			}
			m.seen[key] = true
			if baseline {
				continue
			}
			endpoint := net.JoinHostPort(c.remote.String(), strconv.Itoa(int(c.rport)))
			b := m.bursts[pname]
			if b == nil || time.Since(b.start) > burstWindow {
				m.flushBurst(pname)
				b = &connBurst{start: time.Now(), label: label, path: path, bg: p != nil && p.bg}
				m.bursts[pname] = b
			}
			b.n++
			if b.n > burstLimit {
				b.nExtra++
				if len(b.extra) < 500 {
					b.extra = append(b.extra, endpoint)
				}
				continue
			}
			c, label, path, pname, bg := c, label, path, pname, p != nil && p.bg
			go m.a.safely("network", func() {
				host := m.lookup(c.remote)
				where := endpoint
				if host != "" {
					where = host + " (" + endpoint + ")"
				}
				m.a.emit("network", pcEv{Event: "Connection", Cat: "network", App: label, Path: path, Bg: bg,
					Text: fmt.Sprintf("%s → %s", label, where),
					Data: map[string]any{"ip": c.remote.String(), "port": c.rport, "host": host, "pid": c.pid, "exe": pname, "lan": c.remote.IsPrivate()}})
			})
		}
	}
	m.listen = listening
}

// flushBursts writes the summary line of every burst whose minute is over
// (or of all of them, when all is set).
func (m *netMon) flushBursts(all bool) {
	for k, b := range m.bursts {
		if all || time.Since(b.start) > burstWindow {
			m.flushBurst(k)
		}
	}
}

func (m *netMon) flushBurst(pname string) {
	b := m.bursts[pname]
	delete(m.bursts, pname)
	if b == nil || b.nExtra == 0 {
		return
	}
	m.a.emit("network", pcEv{Event: "ManyConnections", Cat: "network", App: b.label, Path: b.path, Bg: b.bg,
		Text: fmt.Sprintf("%s connected to %d more new places within a minute (%d in all)", b.label, b.nExtra, b.n),
		Data: map[string]any{"exe": pname, "count": b.n, "places": b.extra}})
}

func (m *netMon) lookup(ip net.IP) string {
	k := ip.String()
	if v, ok := m.names.Load(k); ok {
		return v.(string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	names, _ := net.DefaultResolver.LookupAddr(ctx, k)
	host := ""
	if len(names) > 0 {
		host = strings.TrimSuffix(names[0], ".")
	}
	m.names.Store(k, host)
	return host
}
