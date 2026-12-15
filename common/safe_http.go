package common

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrNonPublicAddress 目标地址不是公网地址（回环、内网、链路本地、云厂商元数据段等）。
var ErrNonPublicAddress = errors.New("目标地址不是公网地址")

// IsPublicIP 是不是可以放心让服务端去连的公网单播地址。
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		// 100.64.0.0/10 运营商级 NAT（部分云的内网与元数据也在这段）；0.0.0.0/8；192.0.0.0/24；198.18.0.0/15 基准测试段；240.0.0.0/4 保留
		switch {
		case v4[0] == 0,
			v4[0] == 100 && v4[1]&0xc0 == 64,
			v4[0] == 192 && v4[1] == 0 && v4[2] == 0,
			v4[0] == 198 && v4[1]&0xfe == 18,
			v4[0] >= 240:
			return false
		}
	}
	return true
}

// CheckPublicHTTPURL 存库前的静态检查：必须是 http(s)，主机不能是 localhost 或字面量的非公网 IP。
// 域名解析到内网的情况这里查不出来，由 NewPublicHTTPClient 在建连时拦。
func CheckPublicHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("地址无效")
	}
	if u.User != nil {
		return errors.New("地址无效")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return ErrNonPublicAddress
	}
	if ip := net.ParseIP(host); ip != nil && !IsPublicIP(ip) {
		return ErrNonPublicAddress
	}
	return nil
}

// NewPublicHTTPClient 只连公网地址的 HTTP 客户端，用来拉取用户填的地址。
// 检查放在建连那一刻（拿到的是解析后的真实 IP），所以域名解析到内网、跳转到内网都拦得住。
// 不走环境里的代理：经代理的话这里看到的是代理地址，检查就失效了。
func NewPublicHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if !IsPublicIP(net.ParseIP(host)) {
				return ErrNonPublicAddress
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("跳转次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("地址无效")
			}
			return nil
		},
	}
}
