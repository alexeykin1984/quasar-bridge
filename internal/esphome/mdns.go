package esphome

import (
	"errors"
	"net"
	"os"
	"strings"

	"github.com/grandcat/zeroconf"
)

// Advertise announces the API as _esphomelib._tcp so Home Assistant
// discovers the device. The returned func stops the announcement.
func (s *Server) Advertise(port int) (func(), error) {
	ips := localIPv4()
	if len(ips) == 0 {
		return nil, errors.New("no IPv4 address for mDNS")
	}
	mac := strings.ToLower(strings.ReplaceAll(s.cfg.MAC, ":", ""))
	txt := []string{
		"mac=" + mac,
		"version=" + s.cfg.Version,
		"friendly_name=" + s.cfg.FriendlyName,
		"platform=quasar-bridge",
		"network=wifi",
		"project_name=skrashevich.quasar-bridge",
		"project_version=" + s.cfg.Version,
	}
	srv, err := zeroconf.RegisterProxy(s.cfg.Name, "_esphomelib._tcp", "local.", port, s.cfg.Name, ips, txt, nil)
	if err != nil {
		return nil, err
	}
	return srv.Shutdown, nil
}

func localIPv4() []string {
	var out []string
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				out = append(out, n.IP.String())
			}
		}
	}
	return out
}

// InterfaceMAC returns the MAC of the first up, non-loopback interface with
// an IPv4 address (wlan0 on the speaker), formatted with colon separators.
func InterfaceMAC() string {
	for _, name := range []string{"wlan0", "eth0"} {
		if data, err := os.ReadFile("/sys/class/net/" + name + "/address"); err == nil {
			if v := strings.ToUpper(strings.TrimSpace(string(data))); len(v) == 17 && v != strings.Repeat("00:", 5)+"00" {
				return v
			}
		}
	}
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || len(i.HardwareAddr) != 6 {
			continue
		}
		return strings.ToUpper(i.HardwareAddr.String())
	}
	return ""
}
