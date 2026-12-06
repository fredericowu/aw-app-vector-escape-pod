// robotproxy: a tiny HTTP CONNECT proxy that fixes the robot address wire-pod dials.
//
// Behind a VM or bridge, every inbound connection reaches the pod with the POD'S OWN address
// as its source, so wire-pod records the robot under that address and its SDK calls (volume,
// control, ...) dial the pod itself ("unknown service ...ExternalInterface"). wire-pod's gRPC
// client honours HTTPS_PROXY, so the entrypoint points it here. A CONNECT whose target is one of
// the pod's own addresses (or its gateway) on the robot port is redirected to the real robot;
// every other CONNECT follows the proxy settings the pod was configured with (HTTPS_PROXY /
// NO_PROXY as the proxy process inherited them): through that egress proxy when there is one,
// direct otherwise.
package main

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// podNets returns the subnets the pod itself sits on. The robot is never inside them: anything the
// pod dials there on the robot port is the NAT address wire-pod recorded for it, which may be the
// pod's current address, its gateway, or a PREVIOUS pod address left in wire-pod's file after the
// container was recreated and got a new IP.
func podNets() []*net.IPNet {
	var nets []*net.IPNet
	if as, err := net.InterfaceAddrs(); err == nil {
		for _, a := range as {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
				nets = append(nets, ipn)
			}
		}
	}
	return nets
}

func redirect(target, robot, port string, nets []*net.IPNet) string {
	h, p, err := net.SplitHostPort(target)
	if err != nil || robot == "" || p != port || h == robot {
		return target
	}
	ip := net.ParseIP(h)
	for _, n := range nets {
		if ip != nil && n.Contains(ip) {
			return net.JoinHostPort(robot, p)
		}
	}
	return target
}

// dial connects to target, through the inherited egress proxy when the environment asks for one.
func dial(target string) (net.Conn, error) {
	pu, _ := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: target}})
	if pu == nil {
		return net.DialTimeout("tcp", target, 10*time.Second)
	}
	hp := pu.Host
	if pu.Port() == "" {
		hp = net.JoinHostPort(pu.Hostname(), "80")
	}
	c, err := net.DialTimeout("tcp", hp, 10*time.Second)
	if err != nil {
		return nil, err
	}
	hdr := ""
	if pu.User != nil {
		pw, _ := pu.User.Password()
		hdr = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw)) + "\r\n"
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, hdr)
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, fmt.Errorf("egress proxy refused CONNECT %s", target)
	}
	c.SetReadDeadline(time.Time{})
	return c, nil
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(d, s net.Conn) {
		io.Copy(d, s)
		if t, ok := d.(*net.TCPConn); ok {
			t.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

func main() {
	listen := os.Getenv("ROBOTPROXY_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8899"
	}
	robot, port := os.Getenv("ROBOTPROXY_ROBOT_IP"), os.Getenv("ROBOTPROXY_PORT")
	if port == "" {
		port = "443"
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("robotproxy: listening on %s, robot %q port %s", listen, robot, port)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func(c net.Conn) {
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(c)
			req, err := http.ReadRequest(br)
			if err != nil || req.Method != http.MethodConnect {
				io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
				return
			}
			c.SetReadDeadline(time.Time{})
			target := redirect(req.Host, robot, port, podNets())
			if target != req.Host {
				log.Printf("robotproxy: %s -> %s", req.Host, target)
			}
			up, err := dial(target)
			if err != nil {
				io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
				return
			}
			defer up.Close()
			io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
			if n := br.Buffered(); n > 0 {
				b, _ := br.Peek(n)
				up.Write(b)
			}
			pipe(c, up)
		}(c)
	}
}
