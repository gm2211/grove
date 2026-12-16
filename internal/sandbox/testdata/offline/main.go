// This fixture runs inside an empty Docker image. It inspects its own network
// namespace. UDP connect performs route selection without sending a datagram.
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "deny" {
		conn, err := net.DialTimeout("tcp", os.Args[2], 2*time.Second)
		if conn != nil {
			conn.Close()
		}
		if !isUnreachable(err) {
			panic("expected a routing failure for the Mac's test listener")
		}
		fmt.Println("unreachable")
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "observe" {
		conn, err := net.DialTimeout("tcp4", os.Args[2], 2*time.Second)
		if err != nil {
			panic(err)
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.Copy(os.Stdout, io.LimitReader(conn, 256)); err != nil {
			panic(err)
		}
		return
	}
	if len(os.Args) < 3 {
		panic("missing fixture identity")
	}
	links, err := net.Interfaces()
	if err != nil {
		panic(err)
	}
	// Docker Desktop can populate inactive kernel tunnel devices. None
	// may be up or have an address, and the job has no CAP_NET_ADMIN.
	for _, link := range links {
		if link.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := link.Addrs()
		if err != nil || len(addrs) != 0 || link.Flags&(net.FlagUp|net.FlagRunning) != 0 {
			panic("non-loopback network available")
		}
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil || !strings.Contains(string(status), "NoNewPrivs:\t1\n") || !strings.Contains(string(status), "CapEff:\t0000000000000000\n") {
		panic("unexpected privilege state")
	}
	targets := []string{"192.0.2.10", "192.168.64.1", "172.17.0.2", "100.64.0.1", "fd7a:115c:a1e0::1", "2001:db8::1"}
	for _, ip := range append(targets, os.Args[3:]...) {
		c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP(ip), Port: 9})
		if c != nil {
			c.Close()
		}
		if err == nil || !isUnreachable(err) {
			panic(fmt.Sprintf("unexpected route result for %s: %v", ip, err))
		}
	}
	// Both concurrent jobs must be able to bind the same address independently.
	l, err := net.Listen("tcp4", os.Args[1])
	if err != nil {
		panic(err)
	}
	defer l.Close()
	ns, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		panic(err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		panic(err)
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			panic(err)
		}
		fmt.Fprint(conn, os.Args[2], " ", strings.TrimSpace(string(boot)), " ", ns)
		conn.Close()
	}
}

func isUnreachable(err error) bool {
	return errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EAFNOSUPPORT)
}
