package main

import "testing"

func TestRedirect(t *testing.T) {
	addrs := map[string]bool{"10.89.0.220": true, "10.89.0.1": true}
	cases := []struct{ in, want string }{
		{"10.89.0.220:443", "192.168.1.50:443"},
		{"10.89.0.1:443", "192.168.1.50:443"},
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
