package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestDiscoveryNeedsATokenEndpointAndAWayToStart(t *testing.T) {
	var meta map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(meta)
	}))
	defer srv.Close()
	for name, m := range map[string]map[string]string{
		"no token endpoint": {"authorization_endpoint": "/a"},
		"no way to start":   {"token_endpoint": "/t"},
	} {
		m["issuer"] = srv.URL
		meta = m
		if _, err := Discover(context.Background(), nil, srv.URL); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, m := range map[string]map[string]string{
		"browser only": {"authorization_endpoint": "/a", "token_endpoint": "/t"},
		"device only":  {"device_authorization_endpoint": "/d", "token_endpoint": "/t"},
	} {
		m["issuer"] = srv.URL
		meta = m
		if _, err := Discover(context.Background(), nil, srv.URL); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAStrayRequestToTheLoopbackDoesNotEndTheSignIn(t *testing.T) {
	p := newIDP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tok, err := client(t, p).Loopback(ctx, func(u string) error {
		parsed, _ := url.Parse(u)
		redirect, _ := url.Parse(parsed.Query().Get("redirect_uri"))
		for _, stray := range []string{redirect.String() + "?state=forged&code=x", "http://" + redirect.Host + "/other?state=" + url.QueryEscape(parsed.Query().Get("state"))} {
			res, err := http.Get(stray)
			if err != nil {
				t.Error(err)
				continue
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s answered %d", stray, res.StatusCode)
			}
		}
		return browser(t)(u)
	})
	if err != nil || tok.Subject() != "ana" {
		t.Fatalf("%v %+v", err, tok)
	}
}

func TestRevokeSendsTheHintAndTheClientSecretAndSkipsAnEmptyToken(t *testing.T) {
	var form url.Values
	var user, pass string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = r.ParseForm()
		form = r.PostForm
		user, pass, _ = r.BasicAuth()
	}))
	defer srv.Close()
	c := &Client{Provider: Provider{RevocationURL: srv.URL}, ClientID: "app", ClientSecret: "s3cret"}
	if err := c.Revoke(context.Background(), "", "refresh_token"); err != nil || calls != 0 {
		t.Fatalf("an empty token reached the issuer: %v %d", err, calls)
	}
	if err := c.Revoke(context.Background(), "rt", "refresh_token"); err != nil {
		t.Fatal(err)
	}
	if form.Get("token") != "rt" || form.Get("token_type_hint") != "refresh_token" || user != "app" || pass != "s3cret" {
		t.Fatalf("form %v basic %q:%q", form, user, pass)
	}
	public := &Client{Provider: Provider{RevocationURL: srv.URL}, ClientID: "app"}
	if err := public.Revoke(context.Background(), "rt", ""); err != nil {
		t.Fatal(err)
	}
	if form.Has("token_type_hint") || user != "" {
		t.Fatalf("a public client sent %v basic %q", form, user)
	}
}
