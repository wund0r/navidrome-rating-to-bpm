package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAuthenticationFailureIdentifiesAccountWithoutLeakingSecrets(t *testing.T) {
	const password = " secret+&$\\пароль "
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("u") != "selected-account" {
			t.Error("request used the wrong account")
		}
		// Do not reflect the server's error message: it might contain credentials.
		fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":40,"message":"sensitive-server-detail"}}}`)
	}))
	defer srv.Close()
	client, err := newNavidromeClient(srv.URL, "selected-account", password, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ping(context.Background())
	if err == nil {
		t.Fatal("expected authentication error")
	}
	for _, required := range []string{"selected-account", "Subsonic error 40", "-user-id", "NAVIDROME_PASSWORD", "server logs"} {
		if !strings.Contains(err.Error(), required) {
			t.Errorf("missing diagnostic %q: %v", required, err)
		}
	}
	for _, secret := range []string{password, "sensitive-server-detail", "?u=", "&t=", "&s="} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked sensitive detail %q", secret)
		}
	}
	var safety *syncSafetyError
	if !errors.As(err, &safety) || requests.Load() != 1 {
		t.Fatalf("authentication failure must stop without retry: requests=%d err=%v", requests.Load(), err)
	}
}

func TestPasswordSpecialCharactersArePreserved(t *testing.T) {
	f := newFixture(t)
	f.cfg.password = " secret+&$\\пароль \r\n"
	f.cfg.syncLastPlayed = false
	f.cfg.initSyncPlayer = true
	f.cfg.playerID = ""
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.pings.Load() != 1 || f.plays.Load() != 0 {
		t.Fatal("unexpected initialization requests")
	}
}
