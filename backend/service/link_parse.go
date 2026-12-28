package service

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"x-ui/proxy"
)

var ErrLinkInvalid = errors.New("分享链接无法解析，仅支持 vless://、vmess://、trojan://、ss://、hysteria2://、tuic://")

// parsedLink 是分享链接解析出的节点信息，可转成 endpoint 输出各订阅格式
type parsedLink struct {
	Name     string
	Link     string // 原始链接（已去掉首尾空白）
	Protocol proxy.Protocol
	Address  string // host:port
	endpoint *endpoint
}

// key 返回节点在外部订阅中的身份：链接（去名称）+ 上游名称的哈希。
// 机场常用同入口多名称（同链接不同名是不同节点），必须把名称算进身份；
// 用户在面板改名只改显示名、链接里的上游名不变，所以改名不影响身份
func (p *parsedLink) key() string {
	sum := sha256.Sum256([]byte(stripLinkName(p.Link) + "\x00" + p.Name))
	return hex.EncodeToString(sum[:])
}

// linkKey 只按链接（去名称）标识，用于上游改名时把新旧节点配对保留
func (p *parsedLink) linkKey() string {
	sum := sha256.Sum256([]byte(stripLinkName(p.Link)))
	return hex.EncodeToString(sum[:])
}

func stripLinkName(link string) string {
	if strings.HasPrefix(link, "vmess://") {
		if v, err := decodeVMess(link); err == nil {
			v["ps"] = ""
			if b, err := json.Marshal(v); err == nil {
				return "vmess://" + base64.StdEncoding.EncodeToString(b)
			}
		}
		return link
	}
	if i := strings.Index(link, "#"); i >= 0 {
		return link[:i]
	}
	return link
}

// renameLink 把链接里的节点名称换成 name
func renameLink(link, name string) string {
	if strings.HasPrefix(link, "vmess://") {
		if v, err := decodeVMess(link); err == nil {
			v["ps"] = name
			if b, err := json.Marshal(v); err == nil {
				return "vmess://" + base64.StdEncoding.EncodeToString(b)
			}
		}
		return link
	}
	base := link
	if i := strings.Index(link, "#"); i >= 0 {
		base = link[:i]
	}
	return base + "#" + escapeLink(name)
}

func decodeVMess(link string) (map[string]any, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(link, "vmess://"))
	if i := strings.Index(raw, "#"); i >= 0 {
		raw = raw[:i]
	}
	b, err := decodeBase64Loose(raw)
	if err != nil {
		return nil, err
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// decodeBase64Loose 尝试标准/URL 安全、带或不带填充的 base64
func decodeBase64Loose(s string) ([]byte, error) {
	s = strings.Join(strings.Fields(s), "")
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("base64 解码失败")
}

// parseShareLink 解析一条分享链接。无法转换到 Clash/sing-box 的参数不报错，
// 只标记 noConvert，通用链接格式仍可原样输出。
func parseShareLink(link string) (*parsedLink, error) {
	link = strings.TrimSpace(link)
	scheme, _, ok := strings.Cut(link, "://")
	if !ok {
		return nil, ErrLinkInvalid
	}
	switch strings.ToLower(scheme) {
	case "vless", "trojan":
		return parseURIStreamLink(link, proxy.Protocol(strings.ToLower(scheme)))
	case "vmess":
		return parseVMessLink(link)
	case "ss":
		return parseSSLink(link)
	case "hysteria2", "hy2":
		return parseHysteria2Link(link)
	case "tuic":
		return parseTUICLink(link)
	}
	return nil, ErrLinkInvalid
}

func hostPort(u *url.URL) (string, uint16, error) {
	host := u.Hostname()
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if host == "" || err != nil || port == 0 {
		return "", 0, ErrLinkInvalid
	}
	return host, uint16(port), nil
}

// streamFromQuery 按分享链接的 type/security 等参数组装传输与安全层
func streamFromQuery(q url.Values, e *endpoint) {
	typ := strings.ToLower(q.Get("type"))
	if typ == "" {
		typ = "tcp"
	}
	switch proxy.TransportType(typ) {
	case proxy.TCP:
		e.Transport = proxy.Transport{Type: proxy.TCP}
		if h := q.Get("headerType"); h != "" && h != "none" {
			e.noConvert = true
		}
	case proxy.WebSocket, proxy.HTTPUpgrade:
		e.Transport = proxy.Transport{Type: proxy.TransportType(typ), Path: q.Get("path"), Host: q.Get("host")}
		if e.Transport.Path == "" {
			e.Transport.Path = "/"
		}
	case proxy.GRPC:
		e.Transport = proxy.Transport{Type: proxy.GRPC, ServiceName: q.Get("serviceName")}
	case proxy.XHTTP:
		e.Transport = proxy.Transport{Type: proxy.XHTTP, Path: q.Get("path"), Host: q.Get("host"), Mode: q.Get("mode")}
		if e.Transport.Path == "" {
			e.Transport.Path = "/"
		}
		if e.Transport.Mode == "" {
			e.Transport.Mode = "auto"
		}
	default: // http/h2、kcp、quic 等现有转换不支持
		e.Transport = proxy.Transport{Type: proxy.TCP}
		e.noConvert = true
	}

	security := strings.ToLower(q.Get("security"))
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	switch security {
	case "", "none":
		e.Security = proxy.Security{Type: proxy.SecurityNone}
	case "tls":
		var alpn []string
		if a := q.Get("alpn"); a != "" {
			alpn = strings.Split(a, ",")
		}
		e.Security = proxy.Security{Type: proxy.SecurityTLS, TLS: &proxy.TLS{ServerName: sni, ALPN: alpn}}
		e.insecure = q.Get("allowInsecure") == "1" || strings.EqualFold(q.Get("allowInsecure"), "true") ||
			q.Get("insecure") == "1"
		e.fingerprt = q.Get("fp")
	case "reality":
		e.Security = proxy.Security{Type: proxy.SecurityReality, Reality: &proxy.Reality{
			ServerNames: []string{sni}, ShortIDs: []string{q.Get("sid")},
		}}
		e.publicKey = q.Get("pbk")
		e.fingerprt = q.Get("fp")
		if e.publicKey == "" {
			e.noConvert = true
		}
	default:
		e.Security = proxy.Security{Type: proxy.SecurityNone}
		e.noConvert = true
	}
	if e.Security.TLS != nil && e.Security.TLS.ServerName == "" {
		e.Security.TLS.ServerName = e.Address
	}
}

func parseURIStreamLink(link string, protocol proxy.Protocol) (*parsedLink, error) {
	u, err := url.Parse(link)
	if err != nil || u.User == nil || u.User.Username() == "" {
		return nil, ErrLinkInvalid
	}
	host, port, err := hostPort(u)
	if err != nil {
		return nil, err
	}
	cred, err := url.PathUnescape(u.User.Username())
	if err != nil {
		cred = u.User.Username()
	}
	e := &endpoint{rawLink: link, Address: host, UUID: cred}
	e.Protocol, e.Port = protocol, port
	e.flow = u.Query().Get("flow")
	streamFromQuery(u.Query(), e)
	name := u.Fragment
	return &parsedLink{Name: name, Link: link, Protocol: protocol, Address: net.JoinHostPort(host, strconv.Itoa(int(port))), endpoint: e}, nil
}

func parseVMessLink(link string) (*parsedLink, error) {
	// URL 形式 vmess://uuid@host:port?... 与 vless 同构
	if rest := strings.TrimPrefix(link, "vmess://"); strings.Contains(rest, "@") {
		return parseURIStreamLink(link, proxy.VMess)
	}
	v, err := decodeVMess(link)
	if err != nil {
		return nil, ErrLinkInvalid
	}
	str := func(k string) string {
		switch x := v[k].(type) {
		case string:
			return x
		case float64:
			return strconv.Itoa(int(x))
		}
		return ""
	}
	host := str("add")
	port64, err := strconv.ParseUint(str("port"), 10, 16)
	if host == "" || err != nil || port64 == 0 || str("id") == "" {
		return nil, ErrLinkInvalid
	}
	e := &endpoint{rawLink: link, Address: host, UUID: str("id"), vmessCipher: str("scy")}
	e.Protocol, e.Port = proxy.VMess, uint16(port64)
	e.alterID, _ = strconv.Atoi(str("aid"))
	q := url.Values{}
	net_ := strings.ToLower(str("net"))
	if net_ == "" {
		net_ = "tcp"
	}
	q.Set("type", net_)
	q.Set("path", str("path"))
	q.Set("host", str("host"))
	if net_ == "grpc" {
		q.Set("serviceName", str("path"))
	}
	if str("type") != "" && str("type") != "none" && net_ == "tcp" {
		q.Set("headerType", str("type"))
	}
	if strings.EqualFold(str("tls"), "tls") {
		q.Set("security", "tls")
		q.Set("sni", str("sni"))
		q.Set("alpn", str("alpn"))
		q.Set("fp", str("fp"))
	} else {
		q.Set("security", "none")
	}
	streamFromQuery(q, e)
	return &parsedLink{Name: str("ps"), Link: link, Protocol: proxy.VMess,
		Address: net.JoinHostPort(host, strconv.Itoa(int(port64))), endpoint: e}, nil
}

func parseSSLink(link string) (*parsedLink, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, ErrLinkInvalid
	}
	host, port, err := hostPort(u)
	if err != nil {
		return nil, err
	}
	var method, password string
	if u.User != nil {
		user := u.User.String()
		if pw, ok := u.User.Password(); ok {
			// SIP002 明文形式 method:password@（2022 加密方式）
			method = u.User.Username()
			password = pw
		} else if decoded, derr := decodeBase64Loose(user); derr == nil && strings.Contains(string(decoded), ":") {
			method, password, _ = strings.Cut(string(decoded), ":")
		} else if unesc, uerr := url.PathUnescape(user); uerr == nil && strings.Contains(unesc, ":") {
			method, password, _ = strings.Cut(unesc, ":")
		}
	}
	if method == "" || password == "" {
		return nil, ErrLinkInvalid
	}
	e := &endpoint{rawLink: link, Address: host, UUID: password, ssPass: password}
	e.Protocol, e.Port = proxy.Shadowsocks, port
	e.ss = proxy.ShadowsocksSettings{Method: method}
	e.Transport = proxy.Transport{Type: proxy.TCP}
	e.Security = proxy.Security{Type: proxy.SecurityNone}
	if u.Query().Get("plugin") != "" {
		e.noConvert = true
	}
	return &parsedLink{Name: u.Fragment, Link: link, Protocol: proxy.Shadowsocks,
		Address: net.JoinHostPort(host, strconv.Itoa(int(port))), endpoint: e}, nil
}

// parseHysteria2Link 解析 hysteria2://密码@host[:port]/?sni=&insecure=1&obfs=salamander&obfs-password=&mport=20000-30000#名称
// 端口省略时按官方默认 443；密码可写成 user:pass 形式，整体作为 auth
func parseHysteria2Link(link string) (*parsedLink, error) {
	u, err := url.Parse(link)
	if err != nil || u.User == nil || u.User.Username() == "" || u.Hostname() == "" {
		return nil, ErrLinkInvalid
	}
	host := u.Hostname()
	port := uint16(443)
	if u.Port() != "" {
		p, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || p == 0 {
			return nil, ErrLinkInvalid
		}
		port = uint16(p)
	}
	password := u.User.Username()
	if pw, ok := u.User.Password(); ok {
		password += ":" + pw
	}
	if unesc, err := url.PathUnescape(password); err == nil {
		password = unesc
	}
	q := u.Query()
	e := &endpoint{rawLink: link, Address: host, UUID: password}
	e.Protocol, e.Port = proxy.Hysteria2, port
	e.Transport = proxy.Transport{Type: proxy.TCP}
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	if sni == "" {
		sni = host
	}
	var alpn []string
	if a := q.Get("alpn"); a != "" {
		alpn = strings.Split(a, ",")
	}
	e.Security = proxy.Security{Type: proxy.SecurityTLS, TLS: &proxy.TLS{ServerName: sni, ALPN: alpn}}
	e.insecure = q.Get("insecure") == "1" || strings.EqualFold(q.Get("insecure"), "true") ||
		q.Get("allowInsecure") == "1" || strings.EqualFold(q.Get("allowInsecure"), "true")
	e.fingerprt = q.Get("fp")
	ports := q.Get("mport")
	if ports == "" {
		ports = q.Get("ports")
	}
	e.hy2 = hysteria2Settings{
		obfs:         q.Get("obfs"),
		obfsPassword: q.Get("obfs-password"),
		ports:        ports,
		pinSHA256:    q.Get("pinSHA256"),
		upMbps:       parseMbps(q.Get("upmbps"), q.Get("up")),
		downMbps:     parseMbps(q.Get("downmbps"), q.Get("down")),
		hopInterval:  q.Get("hop-interval"),
	}
	return &parsedLink{Name: u.Fragment, Link: link, Protocol: proxy.Hysteria2,
		Address: net.JoinHostPort(host, strconv.Itoa(int(port))), endpoint: e}, nil
}

// parseMbps 取第一个能解析成正整数的带宽值（Mbps），允许带单位后缀如 "100 Mbps"
func parseMbps(values ...string) int {
	for _, v := range values {
		v = strings.TrimSpace(v)
		end := 0
		for end < len(v) && v[end] >= '0' && v[end] <= '9' {
			end++
		}
		if end == 0 {
			continue
		}
		if n, err := strconv.Atoi(v[:end]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// parseTUICLink 解析 tuic://uuid:password@host:port/?sni=&alpn=h3&congestion_control=bbr&udp_relay_mode=native&allow_insecure=1#名称
func parseTUICLink(link string) (*parsedLink, error) {
	u, err := url.Parse(link)
	if err != nil || u.User == nil || u.User.Username() == "" {
		return nil, ErrLinkInvalid
	}
	host, port, err := hostPort(u)
	if err != nil {
		return nil, err
	}
	uuid := u.User.Username()
	if unesc, err := url.PathUnescape(uuid); err == nil {
		uuid = unesc
	}
	password, _ := u.User.Password()
	if unesc, err := url.PathUnescape(password); err == nil {
		password = unesc
	}
	q := u.Query()
	e := &endpoint{rawLink: link, Address: host, UUID: uuid}
	e.Protocol, e.Port = proxy.TUIC, port
	e.Transport = proxy.Transport{Type: proxy.TCP}
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	if sni == "" {
		sni = host
	}
	alpn := []string{"h3"}
	if a := q.Get("alpn"); a != "" {
		alpn = strings.Split(a, ",")
	}
	e.Security = proxy.Security{Type: proxy.SecurityTLS, TLS: &proxy.TLS{ServerName: sni, ALPN: alpn}}
	truthy := func(v string) bool { return v == "1" || strings.EqualFold(v, "true") }
	e.insecure = truthy(q.Get("allow_insecure")) || truthy(q.Get("allowInsecure")) || truthy(q.Get("insecure"))
	cc := q.Get("congestion_control")
	if cc == "" {
		cc = q.Get("congestion-controller")
	}
	relay := q.Get("udp_relay_mode")
	if relay == "" {
		relay = q.Get("udp-relay-mode")
	}
	e.tuic = tuicSettings{
		password:          password,
		congestionControl: cc,
		udpRelayMode:      relay,
		disableSNI:        truthy(q.Get("disable_sni")) || truthy(q.Get("disable-sni")),
		zeroRTT:           truthy(q.Get("zero_rtt_handshake")) || truthy(q.Get("reduce-rtt")),
		heartbeat:         q.Get("heartbeat"),
	}
	return &parsedLink{Name: u.Fragment, Link: link, Protocol: proxy.TUIC,
		Address: net.JoinHostPort(host, strconv.Itoa(int(port))), endpoint: e}, nil
}

// supportedScheme 判断分享链接协议是否支持；scheme 需已小写
func supportedScheme(scheme string) bool {
	switch scheme {
	case "vless", "vmess", "trojan", "ss", "hysteria2", "hy2", "tuic":
		return true
	}
	return false
}

// linkSchemeName 取链接的协议和名称（# 后片段），解析失败时给跳过明细用
func linkSchemeName(link string) (scheme, name string) {
	scheme, _, _ = strings.Cut(link, "://")
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if i := strings.Index(link, "#"); i >= 0 {
		name = link[i+1:]
		if unesc, err := url.PathUnescape(name); err == nil {
			name = unesc
		}
	}
	return scheme, strings.TrimSpace(name)
}

// endpointForNode 把手动/外部节点的链接解析成 endpoint，名称用节点名
func endpointForNode(name, link string) (*endpoint, error) {
	p, err := parseShareLink(link)
	if err != nil {
		return nil, fmt.Errorf("节点 %s: %w", name, err)
	}
	p.endpoint.Name = name
	return p.endpoint, nil
}
