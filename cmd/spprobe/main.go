// Command spprobe is the readiness check SimplePanel puts into app
// containers, so Swarm only sends traffic to a new version once it answers.
// It is a small static binary because app images may have no shell, curl
// or wget. It is mounted read-only at /.simplepanel/spprobe.
//
//	spprobe tcp PORT [PORT...]   every port accepts a connection
//	spprobe http PORT PATH       GET PATH answers with a 2xx or 3xx status
//
// Each port is tried on 127.0.0.1, ::1 and the container's own addresses,
// because some apps listen only on one of them. Exit status 0 means ready.
package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const timeout = 2 * time.Second

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "not ready:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: spprobe tcp PORT... | spprobe http PORT PATH")
	}
	switch args[0] {
	case "tcp":
		for _, p := range args[1:] {
			port, err := parsePort(p)
			if err != nil {
				return err
			}
			c, err := dialAny(port)
			if err != nil {
				return err
			}
			c.Close()
		}
		return nil
	case "http":
		if len(args) != 3 {
			return fmt.Errorf("usage: spprobe http PORT PATH")
		}
		port, err := parsePort(args[1])
		if err != nil {
			return err
		}
		return checkHTTP(port, args[2])
	}
	return fmt.Errorf("unknown check %q", args[0])
}

func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("bad port %q", s)
	}
	return n, nil
}

// hosts are the addresses an app in this container may listen on.
func hosts() []string {
	out := []string{"127.0.0.1", "::1"}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

func dialAny(port int) (net.Conn, error) {
	var last error
	for _, h := range hosts() {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(h, strconv.Itoa(port)), timeout)
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, fmt.Errorf("nothing accepts connections on port %d (%v)", port, last)
}

func checkHTTP(port int, path string) error {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, " \r\n") {
		return fmt.Errorf("bad path %q", path)
	}
	c, err := dialAny(port)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * timeout))
	req := "GET " + path + " HTTP/1.1\r\nHost: localhost\r\nUser-Agent: SimplePanel-health-check\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fmt.Errorf("no answer from port %d: %v", port, err)
	}
	f := strings.Fields(line)
	if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/") {
		return fmt.Errorf("port %d doesn't speak HTTP", port)
	}
	code, _ := strconv.Atoi(f[1])
	if code < 200 || code >= 400 {
		return fmt.Errorf("GET %s answered %d", path, code)
	}
	return nil
}
