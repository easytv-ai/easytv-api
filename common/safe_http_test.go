package common

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.200", "0.0.0.0", "::1", "fe80::1", "fc00::1", "::ffff:127.0.0.1", "240.0.0.1"} {
		if IsPublicIP(net.ParseIP(s)) {
			t.Errorf("%s should not be public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !IsPublicIP(net.ParseIP(s)) {
			t.Errorf("%s should be public", s)
		}
	}
	if IsPublicIP(nil) {
		t.Error("nil should not be public")
	}
}

func TestCheckPublicHTTPURL(t *testing.T) {
	for _, s := range []string{"http://169.254.169.254/latest/meta-data/", "http://127.0.0.1:6379/", "http://localhost/x.png", "http://[::1]/x.png", "https://10.0.0.5/a.png", "ftp://example.com/a.png", "http://user:pw@example.com/a.png", "http:///a.png", "http://db.internal/a.png"} {
		if CheckPublicHTTPURL(s) == nil {
			t.Errorf("%s should be rejected", s)
		}
	}
	if err := CheckPublicHTTPURL("https://cdn.example.com/a.png"); err != nil {
		t.Errorf("public url rejected: %v", err)
	}
}

// 本机起的服务是回环地址：客户端必须在建连时拒绝，请求不能到达。
func TestPublicHTTPClientRefusesLoopback(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	_, err := NewPublicHTTPClient(5 * time.Second).Get(srv.URL)
	if err == nil || !errors.Is(err, ErrNonPublicAddress) {
		t.Fatalf("err = %v, want ErrNonPublicAddress", err)
	}
	if hit {
		t.Fatal("request reached the loopback server")
	}
}
