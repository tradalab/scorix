package auth

import "testing"

func TestTheSetupLinkUsesThePublicOriginWhenOneIsSet(t *testing.T) {
	cases := []struct{ addr, public, want string }{
		{"127.0.0.1:7878", "http://localhost:7878", "http://localhost:7878"},
		{"127.0.0.1:7878", "https://app.example.com/", "https://app.example.com"},
		{"127.0.0.1:7878", "", "http://127.0.0.1:7878"},
		{"0.0.0.0:80", "", "http://localhost:80"},
		{"127.0.0.1:7878", "not an origin", "http://127.0.0.1:7878"},
	}
	for _, c := range cases {
		if got := setupOrigin(c.addr, c.public); got != c.want {
			t.Errorf("setupOrigin(%q, %q) = %q, want %q", c.addr, c.public, got, c.want)
		}
	}
}
