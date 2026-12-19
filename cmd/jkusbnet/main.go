// jkusbnet: give the host Mac internet over the JetKVM's USB cable.
//
// RigValet's walker gets the target online over a USB-NCM cable network from the helper Mac
// (Activate Mac after an erase needs internet). On the JetKVM door the JetKVM is the helper: it
// is on the LAN, so it adds a CDC-NCM function to its USB gadget and routes the Mac's traffic to
// the LAN. The JetKVM kernel has no netfilter (no NAT) and no bridge, so this uses proxy ARP: the
// Mac gets a real, free LAN address over DHCP, the JetKVM answers ARP for it on eth0 and for the
// LAN on usb0, and forwards between the two. No NAT, no bridge, nothing persistent: a JetKVM
// reboot or `jkusbnet down` removes it all.
//
// Runs ON the JetKVM (armv7, root):
//
//	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -o jkusbnet ./cmd/jkusbnet
//	jkusbnet up -client 192.168.1.250 [-router 192.168.1.1] [-dns 192.168.1.1]   # foreground: DHCP + watchdog
//	jkusbnet down                                                                 # forwarding off, NCM removed
//	jkusbnet status
//
// `up` stays in the foreground serving DHCP; stop it with SIGTERM (it then runs `down`). Pick a
// -client address nothing else uses: `up` refuses if anything answers ARP for it.
//
// The JetKVM app re-creates its gadget config on a reconfigure (changeset_symlink.go removes every
// function link and re-adds the ones it knows), which drops ncm.usb0. The watchdog re-adds it.
// Every re-add re-enumerates the USB device on the Mac (keys and clicks blip for ~1 s).
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
)

const (
	gadget  = "/sys/kernel/config/usb_gadget/jetkvm"
	fn      = "ncm.usb0"
	lanIf   = "eth0"
	leaseS  = 3600
	devMAC  = "02:4a:4b:00:00:01" // the JetKVM's end (usb0)
	hostMAC = "02:4a:4b:00:00:02" // the Mac's end
)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "up":
		fs := flag.NewFlagSet("up", flag.ExitOnError)
		client := fs.String("client", "", "the free LAN address the Mac gets (required)")
		router := fs.String("router", "", "LAN gateway (default: eth0's default route)")
		dns := fs.String("dns", "", "DNS server (default: the router)")
		_ = fs.Parse(os.Args[2:])
		if err := up(*client, *router, *dns); err != nil {
			log.Fatalf("up: %v", err)
		}
	case "down":
		if err := down(); err != nil {
			log.Fatalf("down: %v", err)
		}
	case "status":
		status()
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: jkusbnet up -client <ip> [-router <ip>] [-dns <ip>] | down | status")
	os.Exit(2)
}

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func write(p, v string) error { return os.WriteFile(p, []byte(v), 0644) }

func read(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

func configDir() (string, error) {
	m, _ := filepath.Glob(filepath.Join(gadget, "configs", "*.*"))
	if len(m) == 0 {
		return "", errors.New("no gadget config under " + gadget + "/configs")
	}
	return m[0], nil
}

func linked() bool {
	c, err := configDir()
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(c, fn))
	return err == nil
}

// rebind detaches and re-attaches the gadget so the host re-reads its interfaces. Same door the
// JetKVM app uses (the UDC file); the app's own HID recovery covers the hidg ENXIO race.
func rebind() error {
	udc := read(filepath.Join(gadget, "UDC"))
	if udc == "" {
		m, _ := filepath.Glob("/sys/class/udc/*")
		if len(m) == 0 {
			return errors.New("no UDC")
		}
		udc = filepath.Base(m[0])
	}
	_ = write(filepath.Join(gadget, "UDC"), "\n")
	// The bind can fail ENODEV for a moment after the unbind (2026-12-06, `down`): retry.
	var err error
	for i := 0; i < 6; i++ {
		time.Sleep(300 * time.Millisecond)
		if err = write(filepath.Join(gadget, "UDC"), udc); err == nil {
			return nil
		}
		// EBUSY with the gadget bound to this UDC: the JetKVM app bound it again itself between
		// our unbind and our bind (its USB watcher; "soft-connect without a gadget driver" in
		// dmesg). Its bind reads the config as it is now, ncm link included, so the gadget is
		// bound as asked (m6, 2026-12-19: every `up` failed this way and removed ncm).
		if errors.Is(err, syscall.EBUSY) && read(filepath.Join(gadget, "UDC")) == udc {
			return nil
		}
	}
	return err
}

// crowded names the gadget functions that leave no endpoints for ncm on this UDC: with all six
// of the app's USB devices on, ncm failed to bind ("cdc_network: can't bind, err -19") and the
// gadget stayed unbound, keyboard and mouse included, until ncm was removed (2026-12-06).
func crowded() []string {
	c, err := configDir()
	if err != nil {
		return nil
	}
	var on []string
	for _, f := range []string{"uac1.usb0", "acm.usb0", "hid.usb2"} {
		if _, err := os.Lstat(filepath.Join(c, f)); err == nil {
			on = append(on, f)
		}
	}
	return on
}

func addFunction() error {
	if on := crowded(); len(on) > 0 {
		return fmt.Errorf("no USB endpoints left for ncm while %v are on: turn off audio, serial_console and relative_mouse first (RPC setUsbDevices)", on)
	}
	f := filepath.Join(gadget, "functions", fn)
	if _, err := os.Stat(f); err != nil {
		if err := os.Mkdir(f, 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", f, err)
		}
	}
	// MACs are writable only while the function is not bound; ignore EBUSY on a re-add.
	_ = write(filepath.Join(f, "dev_addr"), devMAC)
	_ = write(filepath.Join(f, "host_addr"), hostMAC)
	c, err := configDir()
	if err != nil {
		return err
	}
	if !linked() {
		if err := os.Symlink(f, filepath.Join(c, fn)); err != nil {
			return fmt.Errorf("link %s: %w", fn, err)
		}
	}
	if err := rebind(); err != nil {
		// Never leave the gadget unbound: that takes the keyboard and mouse with it.
		_ = os.Remove(filepath.Join(c, fn))
		if err2 := rebind(); err2 != nil {
			return fmt.Errorf("bind with ncm: %v; and rebinding without it ALSO failed: %v (reboot the JetKVM)", err, err2)
		}
		return fmt.Errorf("bind with ncm failed (%v); ncm removed, keyboard and mouse rebound", err)
	}
	return nil
}

func removeFunction() error {
	if c, err := configDir(); err == nil && linked() {
		if err := os.Remove(filepath.Join(c, fn)); err != nil {
			return err
		}
		if err := rebind(); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(gadget, "functions", fn))
	return nil
}

func ncmIfname() string {
	return read(filepath.Join(gadget, "functions", fn, "ifname"))
}

func waitIf(name string) error {
	for i := 0; i < 50; i++ {
		if _, err := net.InterfaceByName(name); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("interface %s did not appear", name)
}

func defaultRouter() string {
	// /proc/net/route: Iface Destination Gateway ... (hex, little endian)
	b, _ := os.ReadFile("/proc/net/route")
	for _, l := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(l)
		if len(f) > 2 && f[0] == lanIf && f[1] == "00000000" {
			var g uint32
			fmt.Sscanf(f[2], "%X", &g)
			return net.IPv4(byte(g), byte(g>>8), byte(g>>16), byte(g>>24)).String()
		}
	}
	return ""
}

func lanAddr() (net.IP, net.IPMask, error) {
	i, err := net.InterfaceByName(lanIf)
	if err != nil {
		return nil, nil, err
	}
	as, _ := i.Addrs()
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.To4(), n.Mask, nil
		}
	}
	return nil, nil, errors.New("eth0 has no IPv4 address")
}

func sysctl(k, v string) error {
	return write("/proc/sys/net/ipv4/"+strings.ReplaceAll(k, ".", "/"), v)
}

func up(clientS, routerS, dnsS string) error {
	client := net.ParseIP(clientS).To4()
	if client == nil {
		return errors.New("-client <ip> is required")
	}
	self, mask, err := lanAddr()
	if err != nil {
		return err
	}
	if !(&net.IPNet{IP: self.Mask(mask), Mask: mask}).Contains(client) {
		return fmt.Errorf("%s is not on eth0's subnet %s/%s", client, self.Mask(mask), net.IP(mask))
	}
	if routerS == "" {
		routerS = defaultRouter()
	}
	router := net.ParseIP(routerS).To4()
	if router == nil {
		return errors.New("no router: pass -router")
	}
	dns := router
	if dnsS != "" {
		if dns = net.ParseIP(dnsS).To4(); dns == nil {
			return errors.New("bad -dns")
		}
	}
	// Refuse an address someone already holds (arping exits 0 on a reply).
	if exec.Command("arping", "-q", "-c", "2", "-w", "3", "-I", lanIf, client.String()).Run() == nil {
		return fmt.Errorf("%s answers ARP on the LAN: pick a free address", client)
	}

	if err := addFunction(); err != nil {
		return err
	}
	usb := ncmIfname()
	if usb == "" || strings.Contains(usb, "unnamed") {
		usb = "usb0"
	}
	if err := waitIf(usb); err != nil {
		return err
	}
	if err := configureNet(usb, self, client); err != nil {
		return err
	}
	log.Printf("up: %s on %s, router %s, dns %s; forwarding by proxy ARP (no NAT)", client, usb, router, dns)

	srv, err := server4.NewServer(usb, &net.UDPAddr{IP: net.IPv4zero, Port: dhcpv4.ServerPort}, handler(self, client, mask, router, dns))
	if err != nil {
		return fmt.Errorf("dhcp server: %w", err)
	}
	go func() {
		if err := srv.Serve(); err != nil {
			log.Printf("dhcp: %v", err)
		}
	}()

	// Watchdog: the JetKVM app drops our link on any gadget reconfigure.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case s := <-sig:
			log.Printf("%v: going down", s)
			_ = srv.Close()
			return down()
		case <-t.C:
			if !linked() {
				log.Printf("watchdog: %s was removed (JetKVM app reconfigured the gadget); re-adding", fn)
				if err := addFunction(); err != nil {
					log.Printf("watchdog: %v", err)
					continue
				}
				if err := waitIf(usb); err == nil {
					_ = configureNet(usb, self, client)
				}
			}
		}
	}
}

func configureNet(usb string, self, client net.IP) error {
	steps := [][]string{
		{"ip", "link", "set", usb, "up"},
		{"ip", "addr", "replace", self.String() + "/32", "dev", usb},
		{"ip", "route", "replace", client.String() + "/32", "dev", usb},
	}
	for _, s := range steps {
		if err := run(s[0], s[1:]...); err != nil {
			return err
		}
	}
	for _, k := range []string{"conf." + lanIf + ".proxy_arp", "conf." + usb + ".proxy_arp", "ip_forward"} {
		if err := sysctl(k, "1"); err != nil {
			return fmt.Errorf("sysctl %s: %w", k, err)
		}
	}
	return nil
}

func handler(self, client net.IP, mask net.IPMask, router, dns net.IP) server4.Handler {
	return func(conn net.PacketConn, peer net.Addr, m *dhcpv4.DHCPv4) {
		if m.OpCode != dhcpv4.OpcodeBootRequest {
			return
		}
		var mt dhcpv4.MessageType
		switch m.MessageType() {
		case dhcpv4.MessageTypeDiscover:
			mt = dhcpv4.MessageTypeOffer
		case dhcpv4.MessageTypeRequest:
			if req := m.RequestedIPAddress(); req != nil && !req.Equal(client) {
				mt = dhcpv4.MessageTypeNak
			} else {
				mt = dhcpv4.MessageTypeAck
			}
		default:
			return
		}
		resp, err := dhcpv4.NewReplyFromRequest(m,
			dhcpv4.WithMessageType(mt),
			dhcpv4.WithServerIP(self),
			dhcpv4.WithOption(dhcpv4.OptServerIdentifier(self)),
		)
		if err != nil {
			log.Printf("dhcp reply: %v", err)
			return
		}
		if mt != dhcpv4.MessageTypeNak {
			resp.YourIPAddr = client
			resp.UpdateOption(dhcpv4.OptSubnetMask(mask))
			resp.UpdateOption(dhcpv4.OptRouter(router))
			resp.UpdateOption(dhcpv4.OptDNS(dns))
			resp.UpdateOption(dhcpv4.OptIPAddressLeaseTime(leaseS * time.Second))
		}
		// The client has no address yet: broadcast on usb0 (the conn is bound to it).
		dst := &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
		if _, err := conn.WriteTo(resp.ToBytes(), dst); err != nil {
			log.Printf("dhcp send: %v", err)
			return
		}
		log.Printf("dhcp: %s -> %s %s", m.MessageType(), mt, m.ClientHWAddr)
	}
}

func down() error {
	_ = sysctl("ip_forward", "0")
	_ = sysctl("conf."+lanIf+".proxy_arp", "0")
	if err := removeFunction(); err != nil {
		return err
	}
	log.Printf("down: forwarding off, %s removed", fn)
	return nil
}

func status() {
	fmt.Printf("ncm linked: %v\n", linked())
	fmt.Printf("ifname: %s\n", ncmIfname())
	fmt.Printf("ip_forward: %s\n", read("/proc/sys/net/ipv4/ip_forward"))
	fmt.Printf("eth0 proxy_arp: %s\n", read("/proc/sys/net/ipv4/conf/eth0/proxy_arp"))
	fmt.Printf("UDC: %s\n", read(filepath.Join(gadget, "UDC")))
}
