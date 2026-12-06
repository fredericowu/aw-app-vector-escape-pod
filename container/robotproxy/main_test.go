package main

import (
	"bufio"
	"net"
	"os"
	"testing"
)

func TestRedirect(t *testing.T) {
	addrs := map[string]bool{"10.89.0.220": true, "10.89.0.1": true}
	cases := []struct{ in, want string }{
		{"10.89.0.220:443", "192.168.1.50:443"},
		{"10.89.0.1:443", "192.168.1.50:443"},
		{"10.89.0.99:443", "10.89.0.99:443"}, // another service in the pod subnet is left alone
		{"10.89.0.220:8084", "10.89.0.220:8084"},
		{"api.weather.com:443", "api.weather.com:443"},
		{"192.168.1.50:443", "192.168.1.50:443"},
	}
	for _, c := range cases {
		if got := redirect(c.in, "192.168.1.50", "443", addrs); got != c.want {
			t.Errorf("%s: got %s want %s", c.in, got, c.want)
		}
	}
	if got := redirect("10.89.0.220:443", "", "443", addrs); got != "10.89.0.220:443" {
		t.Errorf("no robot ip must be a no-op, got %s", got)
	}
}

func TestDialUsesInheritedEgressProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, _ := ln.Accept()
		line, _ := bufio.NewReader(c).ReadString('\n')
		got <- line
		c.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
	}()
	t.Setenv("HTTPS_PROXY", "http://"+ln.Addr().String())
	t.Setenv("NO_PROXY", "")
	c, err := dial("api.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if l := <-got; l != "CONNECT api.example.com:443 HTTP/1.1\r\n" {
		t.Errorf("unexpected request line %q", l)
	}
}

func TestPodAddrsIncludesStoredRobotAddresses(t *testing.T) {
	f := t.TempDir() + "/botSdkInfo.json"
	if err := os.WriteFile(f, []byte(`{"robots":[{"esn":"x","ip_address":"10.89.0.77"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if a := podAddrs(f); !a["10.89.0.77"] {
		t.Errorf("stored robot address missing: %v", a)
	}
	if a := podAddrs(f + ".missing"); a["10.89.0.77"] {
		t.Error("unexpected address without a bot file")
	}
}
