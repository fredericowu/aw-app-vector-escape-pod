package main

import (
	"bufio"
	"net"
	"testing"
)

func TestRedirect(t *testing.T) {
	_, n, _ := net.ParseCIDR("10.89.0.7/24")
	addrs := []*net.IPNet{n}
	cases := []struct{ in, want string }{
		{"10.89.0.220:443", "192.168.1.50:443"},
		{"10.89.0.1:443", "192.168.1.50:443"},
		{"10.89.0.99:443", "192.168.1.50:443"}, // a previous pod address, same subnet
		{"10.90.0.5:443", "10.90.0.5:443"},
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
