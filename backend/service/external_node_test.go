package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"x-ui/backend/model"
	"x-ui/proxy"
)

const (
	testVLESS  = "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@hk.example.com:443?encryption=none&flow=xtls-rprx-vision&security=reality&sni=www.example.com&fp=chrome&pbk=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&sid=ab&type=tcp#香港%20VLESS"
	testTrojan = "trojan://secretpw@jp.example.com:443?security=tls&sni=jp.example.com&type=ws&path=%2Fws&host=cdn.example.com#日本%20Trojan"
	testSS     = "ss://YWVzLTI1Ni1nY206cGFzc3dvcmQ@sg.example.com:8388#新加坡%20SS"
)

func testVMessLink() string {
	v := map[string]any{
		"v": "2", "ps": "台湾 VMess", "add": "tw.example.com", "port": "443",
		"id": "3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11", "aid": "0", "scy": "auto",
		"net": "ws", "type": "none", "host": "cdn.example.com", "path": "/vm",
		"tls": "tls", "sni": "tw.example.com",
	}
	b, _ := json.Marshal(v)
	return "vmess://" + base64.StdEncoding.EncodeToString(b)
}

func TestParseShareLinks(t *testing.T) {
	cases := []struct {
		link     string
		protocol proxy.Protocol
		name     string
	}{
		{testVLESS, proxy.VLESS, "香港 VLESS"},
		{testVMessLink(), proxy.VMess, "台湾 VMess"},
		{testTrojan, proxy.Trojan, "日本 Trojan"},
		{testSS, proxy.Shadowsocks, "新加坡 SS"},
	}
	for _, c := range cases {
		p, err := parseShareLink(c.link)
		if err != nil {
			t.Fatalf("%s: %v", c.protocol, err)
		}
		if p.Protocol != c.protocol || p.Name != c.name {
			t.Fatalf("%s: protocol=%s name=%q", c.protocol, p.Protocol, p.Name)
		}
		e := p.endpoint
		e.Name = p.Name
		for _, f := range []SubscriptionFormat{FormatLinks, FormatClash, FormatStash, FormatSingBox} {
			if !e.supports(f) {
				t.Fatalf("%s 应支持 %s", c.protocol, f)
			}
		}
		if !strings.Contains(e.link(), "://") {
			t.Fatalf("%s 链接输出异常: %s", c.protocol, e.link())
		}
		clash := e.clash(false)
		if clash["name"] != c.name || clash["server"] == "" {
			t.Fatalf("%s clash 输出异常: %v", c.protocol, clash)
		}
		sing := e.singBox()
		if sing["tag"] != c.name || sing["server"] == "" {
			t.Fatalf("%s sing-box 输出异常: %v", c.protocol, sing)
		}
	}
	// REALITY 参数应进入 clash/sing-box
	p, _ := parseShareLink(testVLESS)
	p.endpoint.Name = p.Name
	if opts, ok := p.endpoint.clash(false)["reality-opts"].(object); !ok || opts["short-id"] != "ab" {
		t.Fatalf("reality-opts 异常: %v", p.endpoint.clash(false))
	}
	// 改名后通用链接名称跟随
	renamed := renameLink(testVLESS, "新名字")
	if !strings.HasSuffix(renamed, "#"+escapeLink("新名字")) {
		t.Fatalf("改名失败: %s", renamed)
	}
	// SS 插件链接只能输出通用格式
	plugin, err := parseShareLink(strings.Replace(testSS, "#", "?plugin=obfs-local%3Bobfs%3Dhttp#", 1))
	if err != nil {
		t.Fatal(err)
	}
	plugin.endpoint.Name = plugin.Name
	if !plugin.endpoint.supports(FormatLinks) || plugin.endpoint.supports(FormatClash) || plugin.endpoint.supports(FormatSingBox) {
		t.Fatal("带插件的 ss 应只支持通用链接")
	}
	for _, bad := range []string{"", "http://example.com", "vless://nohost", "ss://@@@", "vmess://!!!"} {
		if _, err := parseShareLink(bad); !errors.Is(err, ErrLinkInvalid) {
			t.Fatalf("%q 应解析失败，得到 %v", bad, err)
		}
	}
}

func newExternalTestService(t *testing.T) (*NodeService, *subFixture) {
	t.Helper()
	f := newSubFixture(t)
	if err := f.db.AutoMigrate(&model.NodeGroup{}); err != nil {
		t.Fatal(err)
	}
	create(t, f.db, &[]model.NodeGroup{{Name: "g1"}, {Name: "g2"}, {Name: "g3"}})
	return NewNodeService(f.db), f
}

func TestAddManualAndSubscription(t *testing.T) {
	nodes, f := newExternalTestService(t)
	links := strings.Join([]string{testVLESS, testTrojan, testSS, testVMessLink(), testVLESS, "not-a-link"}, "\n")
	result, err := nodes.AddManual(ManualNodeInput{Links: links, GroupIDs: []uint{1}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 5 || result.Skipped != 1 {
		t.Fatalf("结果异常: %+v", result)
	}
	list, err := nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	var manual []NodeRecord
	for _, n := range list {
		if n.Kind == model.NodeManual {
			manual = append(manual, n)
			if len(n.Protocols) != 1 {
				t.Fatalf("手动节点协议异常: %+v", n)
			}
			if len(n.GroupIDs) != 1 || n.GroupIDs[0] != 1 {
				t.Fatalf("手动节点分组异常: %+v", n)
			}
		}
	}
	if len(manual) != 5 {
		t.Fatalf("手动节点数 %d", len(manual))
	}
	// 同名自动改名
	names := map[string]bool{}
	for _, n := range manual {
		if names[n.Name] {
			t.Fatalf("名称重复: %s", n.Name)
		}
		names[n.Name] = true
	}
	if !names["香港 VLESS"] || !names["香港 VLESS 2"] {
		t.Fatalf("同名去重异常: %v", names)
	}
	// 四种订阅格式都包含手动节点
	for _, format := range []SubscriptionFormat{FormatLinks, FormatClash, FormatStash, FormatSingBox} {
		body, _, err := f.subs.Content(f.user.SubToken, format)
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		text := string(body)
		if format == FormatLinks {
			decoded, err := base64.StdEncoding.DecodeString(text)
			if err != nil {
				t.Fatal(err)
			}
			text = string(decoded)
		}
		wants := []string{"香港 VLESS", "日本 Trojan", "新加坡 SS", "台湾 VMess"}
		if format == FormatLinks {
			wants[3] = "vmess://" // 名称在 base64 里
		}
		for _, want := range wants {
			if !strings.Contains(text, want) && !strings.Contains(text, escapeLink(want)) {
				t.Fatalf("%s 缺少 %s:\n%s", format, want, text)
			}
		}
	}
	// 手动节点不能重置令牌、不能加内核版本
	if _, err := nodes.ResetToken(manual[0].ID); !errors.Is(err, ErrNodeInvalid) {
		t.Fatalf("手动节点重置令牌应拒绝: %v", err)
	}
	// 删除清理分组关系
	if err := nodes.Delete(manual[0].ID); err != nil {
		t.Fatal(err)
	}
	var members int64
	f.db.Model(&model.NodeGroupMember{}).Where("node_id = ?", manual[0].ID).Count(&members)
	if members != 0 {
		t.Fatal("删除后分组关系未清理")
	}
}

func TestExternalImportSync(t *testing.T) {
	nodes, f := newExternalTestService(t)
	const subURL = "https://sub.example.com/token"
	body := base64.StdEncoding.EncodeToString([]byte(strings.Join([]string{testVLESS, testTrojan, testSS}, "\n")))
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(body), nil, nil }

	result, err := nodes.ImportExternal(ExternalSubInput{URL: subURL, GroupIDs: []uint{1}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 3 {
		t.Fatalf("导入结果: %+v", result)
	}
	// 同步：去掉 SS、新增 VMess、VLESS 改名；保留分组
	body2 := strings.Join([]string{
		strings.Replace(testVLESS, "香港%20VLESS", "HK-RENAMED", 1),
		testTrojan, testVMessLink(),
	}, "\n")
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(body2), nil, nil }
	result, err = nodes.ImportExternal(ExternalSubInput{URL: subURL})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 1 || result.Removed != 1 || result.Kept != 2 {
		t.Fatalf("同步结果: %+v", result)
	}
	list, _ := nodes.List()
	var external []NodeRecord
	for _, n := range list {
		if n.Kind == model.NodeExternal {
			external = append(external, n)
			if len(n.GroupIDs) != 1 || n.GroupIDs[0] != 1 {
				t.Fatalf("同步后分组应保留: %s %v", n.Name, n.GroupIDs)
			}
			if n.Name == "新加坡 SS" {
				t.Fatal("消失的节点应被删除")
			}
			if n.Name == "香港 VLESS" {
				t.Fatal("用户没改过名时应跟随订阅改名 HK-RENAMED")
			}
		}
	}
	if len(external) != 3 {
		t.Fatalf("外部节点数 %d", len(external))
	}
	// 同步失败不删旧节点
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return nil, nil, ErrExternalFetch }
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subURL}); !errors.Is(err, ErrExternalFetch) {
		t.Fatalf("应返回拉取错误: %v", err)
	}
	list, _ = nodes.List()
	count := 0
	for _, n := range list {
		if n.Kind == model.NodeExternal {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("同步失败后节点数 %d，应保持 3", count)
	}
	_ = f
}

func TestExternalSourceSyncAndDelete(t *testing.T) {
	nodes, f := newExternalTestService(t)
	const subA = "https://a.example.com/sub"
	const subB = "https://b.example.com/sub"
	bodies := map[string]string{
		subA: strings.Join([]string{testVLESS, testTrojan}, "\n"),
		subB: testSS,
	}
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(raw string) ([]byte, *SubUserinfo, error) { return []byte(bodies[raw]), nil, nil }

	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subA, GroupIDs: []uint{1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subB, GroupIDs: []uint{1}}); err != nil {
		t.Fatal(err)
	}
	// 不存在的来源同步/删除应报未找到，且不把新地址当导入
	if _, err := nodes.SyncExternalSource("https://none.example.com/sub"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("同步不存在来源: %v", err)
	}
	if _, err := nodes.DeleteExternalSource("https://none.example.com/sub"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("删除不存在来源: %v", err)
	}
	if _, err := nodes.SyncExternalSource("  "); !errors.Is(err, ErrExternalURLInvalid) {
		t.Fatalf("同步空来源: %v", err)
	}

	// 按来源一键同步：A 去掉 Trojan、新增 VMess，B 不受影响
	bodies[subA] = strings.Join([]string{testVLESS, testVMessLink()}, "\n")
	result, err := nodes.SyncExternalSource(subA)
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 1 || result.Removed != 1 || result.Kept != 1 {
		t.Fatalf("按来源同步结果: %+v", result)
	}
	list, _ := nodes.List()
	bySource := map[string]int{}
	for _, n := range list {
		if n.Kind == model.NodeExternal {
			bySource[n.Source]++
			if len(n.GroupIDs) != 1 || n.GroupIDs[0] != 1 {
				t.Fatalf("同步后分组应保留: %s %v", n.Name, n.GroupIDs)
			}
		}
	}
	if bySource[subA] != 2 || bySource[subB] != 1 {
		t.Fatalf("同步后各来源节点数: %v", bySource)
	}

	// 按来源一键删除：只删 A 的全部节点并清理分组关系，B 保留
	var aIDs []uint
	for _, n := range list {
		if n.Kind == model.NodeExternal && n.Source == subA {
			aIDs = append(aIDs, n.ID)
		}
	}
	removed, err := nodes.DeleteExternalSource(subA)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("删除数量 %d，应为 2", removed)
	}
	list, _ = nodes.List()
	for _, n := range list {
		if n.Kind == model.NodeExternal && n.Source != subB {
			t.Fatalf("删除后仍有 A 的节点: %+v", n)
		}
	}
	var members int64
	f.db.Model(&model.NodeGroupMember{}).Where("node_id IN ?", aIDs).Count(&members)
	if members != 0 {
		t.Fatalf("删除后 A 的分组关系未清理，剩 %d 条", members)
	}
	// 删完再删应报未找到
	if _, err := nodes.DeleteExternalSource(subA); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("重复删除: %v", err)
	}
}

func TestParseSubscriptionBodyFormats(t *testing.T) {
	clashYAML := `
proxies:
  - name: Clash VLESS
    type: vless
    server: hk.example.com
    port: 443
    uuid: 3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11
    network: ws
    tls: true
    servername: hk.example.com
    ws-opts:
      path: /ws
      headers:
        Host: cdn.example.com
  - name: Clash SS
    type: ss
    server: sg.example.com
    port: 8388
    cipher: aes-256-gcm
    password: password
  - name: Unsupported
    type: anytls
    server: x.example.com
    port: 443
    password: pw
`
	parsed, skipped, err := parseSubscriptionBody([]byte(clashYAML))
	if err != nil || len(parsed) != 2 || len(skipped) != 1 ||
		skipped[0].Name != "Unsupported" || skipped[0].Protocol != "anytls" || skipped[0].Reason != "unsupported_protocol" {
		t.Fatalf("Clash YAML: parsed=%d skipped=%+v err=%v", len(parsed), skipped, err)
	}
	for _, p := range parsed {
		p.endpoint.Name = p.Name
		if !p.endpoint.supports(FormatClash) || !p.endpoint.supports(FormatSingBox) || !p.endpoint.supports(FormatLinks) {
			t.Fatalf("Clash 导入节点 %s 应支持全部格式", p.Name)
		}
	}
	plain, _, err := parseSubscriptionBody([]byte(testVLESS + "\n" + testSS))
	if err != nil || len(plain) != 2 {
		t.Fatalf("明文列表: %d %v", len(plain), err)
	}
	b64 := base64.RawURLEncoding.EncodeToString([]byte(testTrojan))
	decoded, _, err := parseSubscriptionBody([]byte(b64))
	if err != nil || len(decoded) != 1 {
		t.Fatalf("base64 列表: %d %v", len(decoded), err)
	}
	if _, _, err := parseSubscriptionBody([]byte("hello")); !errors.Is(err, ErrExternalEmpty) {
		t.Fatalf("无节点应报错: %v", err)
	}
}

func TestExternalSSRF(t *testing.T) {
	for _, raw := range []string{
		"file:///etc/passwd", "ftp://example.com/sub", "https://127.0.0.1/sub",
		"http://10.0.0.1/sub", "http://192.168.1.1/sub", "http://[::1]/sub",
		"http://169.254.169.254/latest/meta-data", "https://user:pass@example.com/sub",
		"not-a-url",
	} {
		if err := validateExternalURL(raw); !errors.Is(err, ErrExternalURLInvalid) {
			t.Fatalf("%s 应被拒绝: %v", raw, err)
		}
		if _, _, err := fetchExternalSSRF(raw); err == nil {
			t.Fatalf("%s 拉取应失败", raw)
		}
	}
	if err := validateExternalURL("https://sub.example.com/token"); err != nil {
		t.Fatalf("公网地址不应被形式校验拒绝: %v", err)
	}
	// localhost 解析到回环，拨号层应拒绝
	if _, _, err := fetchExternalSSRF("http://localhost:9/sub"); err == nil {
		t.Fatal("localhost 应被拒绝")
	}
}

func TestSubUserinfoParseAndSync(t *testing.T) {
	if got := parseSubUserinfo("upload=100; download=200; total=1000; expire=1893456000"); got == nil ||
		got.Upload != 100 || got.Download != 200 || got.Total != 1000 || got.Expire != 1893456000 {
		t.Fatalf("解析异常: %+v", got)
	}
	if parseSubUserinfo("") != nil || parseSubUserinfo("foo=bar; upload=-1; download=x") != nil {
		t.Fatal("无有效字段应返回 nil")
	}
	nodes, f := newExternalTestService(t)
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	info := &SubUserinfo{Upload: 100, Download: 200, Total: 1000, Expire: 1893456000}
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(testVLESS + "\n" + testTrojan), info, nil
	}
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: "https://sub.example.com/a"}); err != nil {
		t.Fatal(err)
	}
	var stored []model.Node
	if err := f.db.Where("kind = ?", model.NodeExternal).Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("应导入 2 个节点，实际 %d", len(stored))
	}
	for _, n := range stored {
		if n.SubUpload != 100 || n.SubDownload != 200 || n.SubTotal != 1000 || n.SubExpire != 1893456000 {
			t.Fatalf("流量未存入: %+v", n)
		}
	}
	// 同步更新流量
	info = &SubUserinfo{Upload: 300, Download: 400, Total: 2000, Expire: 1924992000}
	if _, err := nodes.SyncExternalSource("https://sub.example.com/a"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Where("kind = ?", model.NodeExternal).Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, n := range stored {
		if n.SubUpload != 300 || n.SubTotal != 2000 || n.SubExpire != 1924992000 {
			t.Fatalf("同步未更新流量: %+v", n)
		}
	}
	// 源站没给响应头时保留上次的值
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(testVLESS + "\n" + testTrojan), nil, nil
	}
	if _, err := nodes.SyncExternalSource("https://sub.example.com/a"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Where("kind = ?", model.NodeExternal).Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, n := range stored {
		if n.SubTotal != 2000 {
			t.Fatalf("无响应头时不应清掉流量: %+v", n)
		}
	}
}

// 同步不能冲掉用户在面板里改过的名字；上游新增节点应插到它在订阅中的相邻位置，
// 而不是一律排到最后（用户刚手动排好的顺序会被新节点打乱到末尾）。
func TestExternalSyncPreservesUserNameAndPosition(t *testing.T) {
	nodes, _ := newExternalTestService(t)
	const subURL = "https://sub2.example.com/token"
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(strings.Join([]string{testVLESS, testSS}, "\n")), nil, nil
	}
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subURL, GroupIDs: []uint{1}}); err != nil {
		t.Fatal(err)
	}
	list, _ := nodes.List()
	for _, n := range list {
		if n.Name == "香港 VLESS" {
			if _, err := nodes.Update(n.ID, NodeInput{Name: "我改的香港", Address: n.Address, GroupIDs: []uint{1}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	renamed := strings.Replace(testVLESS, "香港%20VLESS", "HK-UPSTREAM", 1)
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(strings.Join([]string{renamed, testTrojan, testSS}, "\n")), nil, nil
	}
	result, err := nodes.ImportExternal(ExternalSubInput{URL: subURL})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 1 || result.Kept != 2 || result.Removed != 0 {
		t.Fatalf("同步结果: %+v", result)
	}
	list, _ = nodes.List()
	var names []string
	for _, n := range list {
		if n.Kind == model.NodeExternal {
			names = append(names, n.Name)
		}
	}
	want := []string{"我改的香港", "日本 Trojan", "新加坡 SS"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("同步后名称/顺序 %v，应为 %v", names, want)
	}
}

// 订阅节点数超过上限时必须拒绝同步且不动旧节点，不能截断后把其余旧节点当消失删掉。
func TestExternalSyncOverLimitKeepsOldNodes(t *testing.T) {
	nodes, _ := newExternalTestService(t)
	const subURL = "https://big.example.com/token"
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(testVLESS), nil, nil }
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subURL, GroupIDs: []uint{1}}); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := 0; i <= maxImportNodes; i++ {
		line := strings.Replace(testTrojan, "secretpw", "pw"+strings.Repeat("z", i+1), 1)
		lines = append(lines, line)
	}
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(strings.Join(lines, "\n")), nil, nil
	}
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subURL}); !errors.Is(err, ErrExternalTooMany) {
		t.Fatalf("超过上限应返回 ErrExternalTooMany: %v", err)
	}
	list, _ := nodes.List()
	count := 0
	for _, n := range list {
		if n.Kind == model.NodeExternal {
			count++
			if n.Name != "香港 VLESS" {
				t.Fatalf("旧节点被改动: %s", n.Name)
			}
		}
	}
	if count != 1 {
		t.Fatalf("超限同步后旧节点数 %d，应保持 1", count)
	}
}

const testHysteria2 = "hysteria2://hy2pass@us.example.com:8443/?sni=us.example.com&insecure=1&obfs=salamander&obfs-password=obfspw&mport=20000-30000&pinSHA256=AABBCC&upmbps=50&downmbps=100#美国%20HY2"

func TestHysteria2LinkAndFormats(t *testing.T) {
	p, err := parseShareLink(testHysteria2)
	if err != nil {
		t.Fatal(err)
	}
	if p.Protocol != proxy.Hysteria2 || p.Name != "美国 HY2" || p.Address != "us.example.com:8443" {
		t.Fatalf("解析异常: %+v", p)
	}
	e := p.endpoint
	e.Name = p.Name
	if e.UUID != "hy2pass" || !e.insecure || e.hy2.obfs != "salamander" || e.hy2.obfsPassword != "obfspw" ||
		e.hy2.ports != "20000-30000" || e.hy2.pinSHA256 != "AABBCC" || e.hy2.upMbps != 50 || e.hy2.downMbps != 100 {
		t.Fatalf("endpoint 异常: %+v hy2=%+v", e, e.hy2)
	}
	for _, f := range []SubscriptionFormat{FormatLinks, FormatClash, FormatStash, FormatSingBox} {
		if !e.supports(f) {
			t.Fatalf("hysteria2 应支持 %s", f)
		}
	}
	// 通用链接原样下发（改名后）
	if got := e.link(); !strings.HasPrefix(got, "hysteria2://hy2pass@us.example.com:8443/") ||
		!strings.Contains(got, "mport=20000-30000") {
		t.Fatalf("通用链接异常: %s", got)
	}
	clash := e.clash(false)
	if clash["type"] != "hysteria2" || clash["password"] != "hy2pass" || clash["sni"] != "us.example.com" ||
		clash["skip-cert-verify"] != true || clash["obfs"] != "salamander" || clash["obfs-password"] != "obfspw" ||
		clash["ports"] != "20000-30000" || clash["up"] != 50 || clash["down"] != 100 || clash["fingerprint"] != "AABBCC" {
		t.Fatalf("clash 输出异常: %v", clash)
	}
	if _, ok := clash["tls"]; ok {
		t.Fatalf("clash hysteria2 不应写 tls: %v", clash)
	}
	if stash := e.clash(true); stash["server-cert-fingerprint"] != "AABBCC" {
		t.Fatalf("stash 输出异常: %v", stash)
	}
	sing := e.singBox()
	obfs, _ := sing["obfs"].(object)
	ports, _ := sing["server_ports"].([]string)
	tls, _ := sing["tls"].(object)
	if sing["type"] != "hysteria2" || sing["password"] != "hy2pass" || sing["up_mbps"] != 50 || sing["down_mbps"] != 100 ||
		obfs["type"] != "salamander" || obfs["password"] != "obfspw" ||
		len(ports) != 1 || ports[0] != "20000:30000" || tls["server_name"] != "us.example.com" || tls["insecure"] != true {
		t.Fatalf("sing-box 输出异常: %v", sing)
	}
	// hy2:// 别名、省略端口默认 443、allowInsecure
	alias, err := parseShareLink("hy2://pw@hk.example.com/?allowInsecure=1#别名")
	if err != nil || alias.Protocol != proxy.Hysteria2 || alias.Address != "hk.example.com:443" || !alias.endpoint.insecure {
		t.Fatalf("hy2 别名解析异常: %+v %v", alias, err)
	}
	if _, err := parseShareLink("hysteria2://us.example.com:443#无密码"); !errors.Is(err, ErrLinkInvalid) {
		t.Fatalf("无密码应解析失败: %v", err)
	}
}

func TestHysteria2ClashYAMLAndExternalImport(t *testing.T) {
	yamlBody := `
proxies:
  - name: YAML HY2
    type: hysteria2
    server: us.example.com
    port: 8443
    password: hy2pass
    sni: us.example.com
    skip-cert-verify: true
    obfs: salamander
    obfs-password: obfspw
    ports: 20000-30000
    up: "50 Mbps"
    down: 100
    fingerprint: AABBCC
`
	parsed, skipped, err := parseSubscriptionBody([]byte(yamlBody))
	if err != nil || len(parsed) != 1 || len(skipped) != 0 {
		t.Fatalf("Clash YAML hysteria2: parsed=%d skipped=%+v err=%v", len(parsed), skipped, err)
	}
	p := parsed[0]
	if p.Protocol != proxy.Hysteria2 || p.Name != "YAML HY2" {
		t.Fatalf("YAML 解析异常: %+v", p)
	}
	e := p.endpoint
	e.Name = p.Name
	for _, f := range []SubscriptionFormat{FormatLinks, FormatClash, FormatStash, FormatSingBox} {
		if !e.supports(f) {
			t.Fatalf("YAML 导入的 hysteria2 应支持 %s", f)
		}
	}
	if clash := e.clash(false); clash["ports"] != "20000-30000" || clash["up"] != 50 || clash["down"] != 100 {
		t.Fatalf("YAML 往返 clash 异常: %v", clash)
	}
	// 外部订阅明文/base64 列表里的 hysteria2 不跳过，导入后协议徽标数据正确
	nodes, _ := newExternalTestService(t)
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) {
		return []byte(testHysteria2 + "\n" + testVLESS), nil, nil
	}
	result, err := nodes.ImportExternal(ExternalSubInput{URL: "https://sub.example.com/token", GroupIDs: []uint{1}})
	if err != nil || result.Added != 2 || result.Skipped != 0 {
		t.Fatalf("外部导入 hysteria2: %+v %v", result, err)
	}
	list, err := nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range list {
		if n.Protocol == string(proxy.Hysteria2) {
			found = true
			if len(n.Protocols) != 1 || n.Protocols[0] != proxy.Hysteria2 {
				t.Fatalf("协议徽标数据异常: %v", n.Protocols)
			}
		}
	}
	if !found {
		t.Fatal("导入后没有 hysteria2 节点")
	}
	// 手动添加同样不跳过
	manual, err := nodes.AddManual(ManualNodeInput{Links: testHysteria2, GroupIDs: []uint{1}})
	if err != nil || manual.Added != 1 || manual.Skipped != 0 {
		t.Fatalf("手动添加 hysteria2: %+v %v", manual, err)
	}
}

const testTUIC = "tuic://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11:tuicpw@us.example.com:443/?sni=us.example.com&alpn=h3&congestion_control=bbr&udp_relay_mode=native&allow_insecure=1#美国%20TUIC"

func TestTUICLinkAndFormats(t *testing.T) {
	p, err := parseShareLink(testTUIC)
	if err != nil || p.Protocol != proxy.TUIC || p.Name != "美国 TUIC" || p.Address != "us.example.com:443" {
		t.Fatalf("tuic 解析异常: %+v %v", p, err)
	}
	e := p.endpoint
	e.Name = p.Name
	for _, f := range []SubscriptionFormat{FormatLinks, FormatClash, FormatStash, FormatSingBox} {
		if !e.supports(f) {
			t.Fatalf("tuic 应支持 %s", f)
		}
	}
	clash := e.clash(false)
	if clash["type"] != "tuic" || clash["uuid"] != "3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11" ||
		clash["password"] != "tuicpw" || clash["congestion-controller"] != "bbr" ||
		clash["udp-relay-mode"] != "native" || clash["skip-cert-verify"] != true {
		t.Fatalf("clash tuic 输出异常: %v", clash)
	}
	sing := e.singBox()
	tls, _ := sing["tls"].(object)
	if sing["type"] != "tuic" || sing["congestion_control"] != "bbr" || tls["insecure"] != true {
		t.Fatalf("sing-box tuic 输出异常: %v", sing)
	}
	// Clash YAML 导入往返
	yamlBody := "\nproxies:\n  - name: YAML TUIC\n    type: tuic\n    server: us.example.com\n    port: 443\n    uuid: 3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11\n    password: tuicpw\n    sni: us.example.com\n    alpn: [h3]\n    skip-cert-verify: true\n    congestion-controller: bbr\n    udp-relay-mode: native\n"
	parsed, details, err := parseSubscriptionBody([]byte(yamlBody))
	if err != nil || len(parsed) != 1 || len(details) != 0 || parsed[0].Protocol != proxy.TUIC {
		t.Fatalf("Clash YAML tuic: parsed=%d details=%+v err=%v", len(parsed), details, err)
	}
	parsed[0].endpoint.Name = parsed[0].Name
	if c := parsed[0].endpoint.clash(false); c["congestion-controller"] != "bbr" || c["password"] != "tuicpw" {
		t.Fatalf("YAML tuic 往返异常: %v", c)
	}
}

func TestSkippedDetails(t *testing.T) {
	// 明文列表：不支持协议、解析失败、重复都给出明细
	body := strings.Join([]string{
		testVLESS,
		"anytls://pw@x.example.com:443#不支持节点",
		"vless://broken",
		testVLESS, // 重复，同步时计 duplicate
		testTUIC,
	}, "\n")
	nodes, _ := newExternalTestService(t)
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(body), nil, nil }
	result, err := nodes.ImportExternal(ExternalSubInput{URL: "https://sub.example.com/token", GroupIDs: []uint{1}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 2 || result.Skipped != 3 || len(result.Details) != 3 {
		t.Fatalf("跳过统计异常: %+v", result)
	}
	want := []SkippedDetail{
		{Name: "不支持节点", Protocol: "anytls", Reason: "unsupported_protocol"},
		{Protocol: "vless", Reason: "parse_failed"},
		{Name: "香港 VLESS", Protocol: "vless", Reason: "duplicate"},
	}
	for i, w := range want {
		if result.Details[i] != w {
			t.Fatalf("明细 %d: got %+v want %+v", i, result.Details[i], w)
		}
	}
	// 手动添加同样给明细
	manual, err := nodes.AddManual(ManualNodeInput{Links: testTUIC + "\nanytls://pw@x.example.com:443#A", GroupIDs: []uint{1}})
	if err != nil || manual.Added != 1 || manual.Skipped != 1 ||
		len(manual.Details) != 1 || manual.Details[0].Reason != "unsupported_protocol" {
		t.Fatalf("手动添加明细异常: %+v %v", manual, err)
	}
}

// 同链接不同名（机场同入口多名称）是不同节点，全部保留；
// 完全相同（链接+名称）才算重复。同步、删名、手动改名、上游改名都不能误删/重复新增
func TestExternalSameLinkDifferentNames(t *testing.T) {
	nodes, f := newExternalTestService(t)
	const subURL = "https://same.example.com/token"
	oldFetch := fetchExternal
	defer func() { fetchExternal = oldFetch }()
	base := strings.Split(testVLESS, "#")[0]
	body := strings.Join([]string{
		base + "#套餐到期：长期有效",
		base + "#日本高速01",
		base + "#新加坡高速07",
		base + "#日本高速01", // 与第 2 条完全相同，应跳过
		testTrojan,
	}, "\n")
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(body), nil, nil }
	result, err := nodes.ImportExternal(ExternalSubInput{URL: subURL, GroupIDs: []uint{1}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 4 || result.Skipped != 1 || len(result.Details) != 1 || result.Details[0].Reason != "duplicate" {
		t.Fatalf("同链接多名导入异常: %+v", result)
	}
	externalNames := func() []string {
		list, _ := nodes.List()
		var names []string
		for _, n := range list {
			if n.Kind == model.NodeExternal {
				names = append(names, n.Name)
			}
		}
		return names
	}
	want := []string{"套餐到期：长期有效", "日本高速01", "新加坡高速07", "日本 Trojan"}
	if got := externalNames(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("导入后节点 %v，应为 %v", got, want)
	}
	// 旧版本 SourceKey 只按链接算，升级后首次同步也要正确匹配不重复新增
	var stored []model.Node
	if err := f.db.Where("kind = ?", model.NodeExternal).Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, n := range stored {
		op, _ := parseShareLink(n.Link)
		if err := f.db.Model(&model.Node{}).Where("id = ?", n.ID).Update("source_key", op.linkKey()).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 再次同步不重复新增、不删除
	result, err = nodes.ImportExternal(ExternalSubInput{URL: subURL})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 0 || result.Kept != 4 || result.Removed != 0 {
		t.Fatalf("再次同步异常: %+v", result)
	}
	// 手动改名后同步保留改名，同链接其他节点不受影响
	list, _ := nodes.List()
	for _, n := range list {
		if n.Name == "日本高速01" {
			if _, err := nodes.Update(n.ID, NodeInput{Name: "我改的日本", Address: n.Address, GroupIDs: []uint{1}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := nodes.ImportExternal(ExternalSubInput{URL: subURL}); err != nil {
		t.Fatal(err)
	}
	want[1] = "我改的日本"
	if got := externalNames(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("手动改名同步后 %v，应为 %v", got, want)
	}
	// 上游删掉一个名称只删对应节点；上游改名保留原节点（分组/顺序不变）
	body = strings.Join([]string{
		base + "#套餐到期：长期有效",
		base + "#日本高速01改名",
		testTrojan,
	}, "\n")
	fetchExternal = func(string) ([]byte, *SubUserinfo, error) { return []byte(body), nil, nil }
	result, err = nodes.ImportExternal(ExternalSubInput{URL: subURL})
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 0 || result.Kept != 3 || result.Removed != 1 {
		t.Fatalf("删名/上游改名同步异常: %+v", result)
	}
	want = []string{"套餐到期：长期有效", "我改的日本", "日本 Trojan"}
	if got := externalNames(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("删名/上游改名后 %v，应为 %v", got, want)
	}
	// 手动添加同链接不同名同样全部保留
	manual, err := nodes.AddManual(ManualNodeInput{
		Links: base + "#手动甲\n" + base + "#手动乙", GroupIDs: []uint{1},
	})
	if err != nil || manual.Added != 2 || manual.Skipped != 0 {
		t.Fatalf("手动同链接多名异常: %+v %v", manual, err)
	}
}
