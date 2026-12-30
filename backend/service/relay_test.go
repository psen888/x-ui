package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"x-ui/backend/config"
	"x-ui/backend/model"
	"x-ui/proxy"
)

// relayFixture 建好：管理节点 relay（自动中转 -> target.example.com:8443）、
// 手动节点 target（vless 链接指向同一地址）、套餐含两节点所在分组、两个用户
type relayFixture struct {
	db       *gorm.DB
	users    *UserService
	relay    model.Node
	inbound  *InboundRecord
	plan     model.Plan
	userA    *UserRecord
	userB    *UserRecord
	syncSvc  *CoreSyncService
	subSvc   *SubscriptionService
	manualID uint
}

func newRelayFixture(t *testing.T, trafficLimit int64) *relayFixture {
	t.Helper()
	db, err := config.Database{Type: config.SQLite, Path: filepath.Join(t.TempDir(), "test.db")}.Open()
	if err != nil {
		t.Fatal(err)
	}
	err = db.AutoMigrate(&model.User{}, &model.Plan{}, &model.Setting{}, &model.PlanGroup{},
		&model.Node{}, &model.NodeGroup{}, &model.NodeGroupMember{}, &model.CoreBatch{},
		&model.Inbound{}, &model.RelayPort{}, &model.Certificate{})
	if err != nil {
		t.Fatal(err)
	}
	users, err := NewUserService(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f := &relayFixture{db: db, users: users}
	f.plan = model.Plan{Name: "p", TrafficLimit: trafficLimit}
	if err := db.Create(&f.plan).Error; err != nil {
		t.Fatal(err)
	}
	group := model.NodeGroup{Name: "g"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.PlanGroup{PlanID: f.plan.ID, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	f.relay = model.Node{Name: "relay", Address: "relay.example.com", Kind: model.NodeManaged}
	f.relay.NewToken()
	if err := db.Create(&f.relay).Error; err != nil {
		t.Fatal(err)
	}
	manual := model.Node{Name: "target", Address: "target.example.com:8443", Kind: model.NodeManual,
		Protocol: "vless",
		Link:     "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@target.example.com:8443?encryption=none&type=tcp&security=tls&sni=target.example.com#target"}
	manual.NewToken()
	if err := db.Create(&manual).Error; err != nil {
		t.Fatal(err)
	}
	f.manualID = manual.ID
	for _, nodeID := range []uint{f.relay.ID, manual.ID} {
		if err := db.Create(&model.NodeGroupMember{NodeID: nodeID, GroupID: group.ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	inbounds := NewInboundService(db)
	f.inbound, err = inbounds.Create(f.relay.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 30000, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"target.example.com","port":8443,"network":"tcp,udp"}`)},
		Enabled: true, RelayAuto: true, RelayPortStart: 31000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.userA, err = users.Create(UserInput{Username: "a", Role: model.RoleUser, Enabled: true, PlanID: f.plan.ID}); err != nil {
		t.Fatal(err)
	}
	if f.userB, err = users.Create(UserInput{Username: "b", Role: model.RoleUser, Enabled: true, PlanID: f.plan.ID}); err != nil {
		t.Fatal(err)
	}
	f.syncSvc = NewCoreSyncService(db, users, NewCoreStatusStore())
	f.subSvc = NewSubscriptionService(db, users)
	return f
}

func (f *relayFixture) config(t *testing.T) *proxy.NodeConfig {
	t.Helper()
	resp, err := f.syncSvc.Sync(f.relay.ID, proxy.Xray, proxy.SyncRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Config == nil {
		t.Fatal("应下发配置")
	}
	return resp.Config
}

func relayPortsByUser(cfg *proxy.NodeConfig) map[uint]uint16 {
	ports := make(map[uint]uint16)
	for _, in := range cfg.Inbounds {
		if in.Protocol == proxy.DokodemoDoor {
			ports[in.UserID] = in.Port
		}
	}
	return ports
}

// TestRelayAutoPorts 两用户各分配不同专属端口、共享端口不下发、分配稳定不乱跳；
// 流量按用户分别入账；超额后该用户端口不再下发（停转发），另一用户不受影响
func TestRelayAutoPorts(t *testing.T) {
	f := newRelayFixture(t, 1000)
	ports := relayPortsByUser(f.config(t))
	if len(ports) != 2 || ports[f.userA.ID] == 0 || ports[f.userB.ID] == 0 || ports[f.userA.ID] == ports[f.userB.ID] {
		t.Fatalf("两用户应各有不同专属端口: %v", ports)
	}
	if ports[f.userA.ID] == 30000 || ports[f.userB.ID] == 30000 {
		t.Fatalf("共享端口不应下发: %v", ports)
	}
	if ports[f.userA.ID] < 31000 || ports[f.userB.ID] < 31000 {
		t.Fatalf("应从起始端口分配: %v", ports)
	}
	// 再次同步端口不变
	again := relayPortsByUser(f.config(t))
	if again[f.userA.ID] != ports[f.userA.ID] || again[f.userB.ID] != ports[f.userB.ID] {
		t.Fatalf("端口分配应稳定: %v -> %v", ports, again)
	}

	// 两用户流量分别入账；A 用完后其端口停下发，B 不受影响
	resp, err := f.syncSvc.Sync(f.relay.ID, proxy.Xray, proxy.SyncRequest{
		Batch:   "b1",
		Traffic: []proxy.UserTraffic{{UserID: f.userA.ID, Up: 500, Down: 500}, {UserID: f.userB.ID, Up: 10, Down: 20}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var a, b model.User
	if err := f.db.First(&a, f.userA.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.First(&b, f.userB.ID).Error; err != nil {
		t.Fatal(err)
	}
	if a.TrafficUp != 500 || a.TrafficDown != 500 || b.TrafficUp != 10 || b.TrafficDown != 20 {
		t.Fatalf("流量应分别入账: a=%d/%d b=%d/%d", a.TrafficUp, a.TrafficDown, b.TrafficUp, b.TrafficDown)
	}
	ports = relayPortsByUser(resp.Config)
	if _, ok := ports[f.userA.ID]; ok {
		t.Fatalf("超额用户端口不应再下发: %v", ports)
	}
	if ports[f.userB.ID] != again[f.userB.ID] {
		t.Fatalf("另一用户端口应保留不变: %v", ports)
	}
	// 分配记录保留，流量清零恢复后端口还是原来那个
	if err := f.db.Model(&model.User{}).Where("id = ?", f.userA.ID).
		UpdateColumns(map[string]any{"traffic_up": 0, "traffic_down": 0}).Error; err != nil {
		t.Fatal(err)
	}
	ports = relayPortsByUser(f.config(t))
	if ports[f.userA.ID] != again[f.userA.ID] {
		t.Fatalf("恢复后端口应不变: %v", ports)
	}
}

// TestRelayAutoSubscription 订阅里目标手动节点改指向中转地址和用户专属端口，
// 两用户端口不同、节点名不变；对应不上时不改写保持直连、共享端口保持原转发
func TestRelayAutoSubscription(t *testing.T) {
	f := newRelayFixture(t, 0)
	ports := relayPortsByUser(f.config(t))

	linkOf := func(user *UserRecord) string {
		body, _, err := f.subSvc.Content(user.SubToken, FormatLinks)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(string(body))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	linkA, linkB := linkOf(f.userA), linkOf(f.userB)
	if !strings.Contains(linkA, "@relay.example.com:"+itoa(int(ports[f.userA.ID]))) {
		t.Fatalf("A 的订阅应改指向中转专属端口 %d: %s", ports[f.userA.ID], linkA)
	}
	if !strings.Contains(linkB, "@relay.example.com:"+itoa(int(ports[f.userB.ID]))) {
		t.Fatalf("B 的订阅应改指向中转专属端口 %d: %s", ports[f.userB.ID], linkB)
	}
	if !strings.Contains(linkA, "#target") || strings.Contains(linkA, "@target.example.com") {
		t.Fatalf("节点名应不变且不再直连目标: %s", linkA)
	}
	// Clash 格式同样改写
	body, _, err := f.subSvc.Content(f.userA.SubToken, FormatClash)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "relay.example.com") || !strings.Contains(string(body), "port: "+itoa(int(ports[f.userA.ID]))) {
		t.Fatalf("Clash 订阅应改指向中转专属端口:\n%s", body)
	}

	// 中转目标改成对应不上的地址：不分配、不改写，订阅保持直连，列表标记未匹配
	inbounds := NewInboundService(f.db)
	_, err = inbounds.Update(f.inbound.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 30000, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"other.example.com","port":8443,"network":"tcp"}`)},
		Enabled: true, RelayAuto: true, RelayPortStart: 31000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := relayPortsByUser(f.config(t)); len(got) != 1 || got[0] != 30000 {
		t.Fatalf("对应不上时不应下发专属端口，但共享端口应保持原转发: %v", got)
	}
	if link := linkOf(f.userA); !strings.Contains(link, "@target.example.com:8443") {
		t.Fatalf("对应不上时订阅应保持直连: %s", link)
	}
	records, err := inbounds.List(f.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || !records[0].RelayAuto || records[0].RelayMatched {
		t.Fatalf("列表应标记自动中转未匹配: %+v", records)
	}
}

// TestRelayPortSummary 列表/修改返回带已分配专属端口汇总（数量、最小、最大），
// 供界面提示安全组放行范围；无分配和非自动中转时为 0
func TestRelayPortSummary(t *testing.T) {
	f := newRelayFixture(t, 0)
	inbounds := NewInboundService(f.db)
	find := func(records []InboundRecord, id uint) InboundRecord {
		t.Helper()
		for _, r := range records {
			if r.ID == id {
				return r
			}
		}
		t.Fatalf("列表里应有入站 %d: %+v", id, records)
		return InboundRecord{}
	}

	// 尚未分配（未同步）时汇总为 0
	records, err := inbounds.List(f.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := find(records, f.inbound.ID); r.RelayPortCount != 0 || r.RelayPortMin != 0 || r.RelayPortMax != 0 {
		t.Fatalf("无分配时汇总应为 0: %+v", r)
	}

	// 同步分配两用户专属端口后，汇总与实际分配一致
	ports := relayPortsByUser(f.config(t))
	lo, hi := ports[f.userA.ID], ports[f.userB.ID]
	if lo > hi {
		lo, hi = hi, lo
	}
	records, err = inbounds.List(f.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := find(records, f.inbound.ID); r.RelayPortCount != 2 || r.RelayPortMin != lo || r.RelayPortMax != hi {
		t.Fatalf("汇总应为 2 个 %d-%d: %+v", lo, hi, r)
	}

	// 修改（含切换启用走的同一路径）返回同样带汇总和匹配标记
	updated, err := inbounds.Update(f.inbound.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 30000, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"target.example.com","port":8443,"network":"tcp,udp"}`)},
		Enabled: false, RelayAuto: true, RelayPortStart: 31000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.RelayMatched || updated.RelayPortCount != 2 || updated.RelayPortMin != lo || updated.RelayPortMax != hi {
		t.Fatalf("修改返回应带汇总与匹配标记: %+v", updated)
	}

	// 非自动中转不计算：即使有残留分配记录也保持 0
	plain, err := inbounds.Create(f.relay.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 30001, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"target.example.com","port":8443,"network":"tcp"}`)},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.RelayPort{NodeID: f.relay.ID, InboundID: plain.ID, UserID: f.userA.ID, Port: 32000}).Error; err != nil {
		t.Fatal(err)
	}
	records, err = inbounds.List(f.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := find(records, plain.ID); r.RelayAuto || r.RelayPortCount != 0 || r.RelayPortMin != 0 || r.RelayPortMax != 0 {
		t.Fatalf("非自动中转汇总应为 0: %+v", r)
	}
	// 自动中转的汇总不受该残留记录影响
	if r := find(records, f.inbound.ID); r.RelayPortCount != 2 || r.RelayPortMin != lo || r.RelayPortMax != hi {
		t.Fatalf("自动中转汇总不应被其他入站影响: %+v", r)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestRelayAutoManualPointingAtRelay 实测配置：手动节点地址已手动指向中转
// 节点地址:中转共享端口（而非目标地址），也应匹配：分配专属端口、订阅改写
// 为中转地址+专属端口、共享端口不再下发
func TestRelayAutoManualPointingAtRelay(t *testing.T) {
	f := newRelayFixture(t, 0)
	link := "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@relay.example.com:30000?encryption=none&type=tcp&security=tls&sni=target.example.com#target"
	if err := f.db.Model(&model.Node{}).Where("id = ?", f.manualID).
		UpdateColumns(map[string]any{"address": "relay.example.com:30000", "link": link}).Error; err != nil {
		t.Fatal(err)
	}
	ports := relayPortsByUser(f.config(t))
	if len(ports) != 2 || ports[f.userA.ID] < 31000 || ports[f.userB.ID] < 31000 ||
		ports[f.userA.ID] == ports[f.userB.ID] {
		t.Fatalf("手动节点指向中转时应为两用户分配不同专属端口: %v", ports)
	}
	if _, ok := ports[0]; ok {
		t.Fatalf("匹配时共享端口不应下发: %v", ports)
	}
	body, _, err := f.subSvc.Content(f.userA.SubToken, FormatLinks)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "@relay.example.com:"+itoa(int(ports[f.userA.ID]))) ||
		strings.Contains(string(raw), "@relay.example.com:30000") {
		t.Fatalf("订阅应改写为中转地址+专属端口: %s", raw)
	}
	records, err := NewInboundService(f.db).List(f.relay.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || !records[0].RelayMatched {
		t.Fatalf("列表应标记自动中转已匹配: %+v", records)
	}
}

// TestRelayAutoOwnTargetNoCrossCount 实测串账：中转目标是本面板管理节点入站，
// 手动节点链接凭据是用户 A 的 UUID。B 经中转使用时目标入站会把流量记到 A。
// 修复后：订阅凭据换成使用者本人并改走专属端口，专属端口只限设备数不计流量
// （RelayDeviceOnly），流量只在目标按本人统计一次；共享端口不下发，
// 否则经共享端口可绕过中转侧设备数限制
func TestRelayAutoOwnTargetNoCrossCount(t *testing.T) {
	f := newRelayFixture(t, 0)
	// 手动节点链接凭据换成 A 的 UUID（用户从 A 的订阅里复制建的手动节点）
	link := "vless://" + f.userA.UUID + "@relay.example.com:30000?encryption=none&type=tcp&security=tls&sni=target.example.com#target"
	if err := f.db.Model(&model.Node{}).Where("id = ?", f.manualID).
		UpdateColumns(map[string]any{"address": "relay.example.com:30000", "link": link}).Error; err != nil {
		t.Fatal(err)
	}
	// 目标 target.example.com:8443 是本面板管理节点的 VLESS 入站
	target := model.Node{Name: "awsus", Address: "target.example.com", Kind: model.NodeManaged}
	target.NewToken()
	if err := f.db.Create(&target).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := NewInboundService(f.db).Create(target.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 8443, Protocol: proxy.VLESS, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"flow":""}`)},
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// 两用户各分配专属端口、共享端口不下发，专属端口标记只限设备不计流量
	cfg := f.config(t)
	ports := relayPortsByUser(cfg)
	if len(ports) != 2 || ports[f.userA.ID] < 31000 || ports[f.userB.ID] < 31000 ||
		ports[f.userA.ID] == ports[f.userB.ID] {
		t.Fatalf("自有目标时应为两用户分配不同专属端口: %v", ports)
	}
	if _, ok := ports[0]; ok {
		t.Fatalf("自有目标时共享端口不应下发（绕过设备数限制）: %v", ports)
	}
	for _, in := range cfg.Inbounds {
		if in.Protocol == proxy.DokodemoDoor && !in.RelayDeviceOnly {
			t.Fatalf("自有目标专属端口应标记 RelayDeviceOnly 不计流量: %+v", in)
		}
	}
	linkOf := func(user *UserRecord) string {
		body, _, err := f.subSvc.Content(user.SubToken, FormatLinks)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(string(body))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	linkB := linkOf(f.userB)
	if !strings.Contains(linkB, "vless://"+f.userB.UUID+"@relay.example.com:"+itoa(int(ports[f.userB.ID]))) {
		t.Fatalf("B 的订阅凭据应换成本人并走专属端口: %s", linkB)
	}
	if strings.Contains(linkB, f.userA.UUID) {
		t.Fatalf("B 的订阅不应含 A 的凭据（串账）: %s", linkB)
	}
	if linkA := linkOf(f.userA); !strings.Contains(linkA, "vless://"+f.userA.UUID+"@relay.example.com:"+itoa(int(ports[f.userA.ID]))) {
		t.Fatalf("A 的订阅应保持本人凭据走专属端口: %s", linkA)
	}
}

// TestRelayTwoRelaysSameTarget 两个不同中转指向同一目标节点：
// 手动节点分别指向两个中转入口，订阅应分别改写到各自中转的专属端口，
// 不能第一个中转把两个手动节点都改走、第二个被跳过
func TestRelayTwoRelaysSameTarget(t *testing.T) {
	f := newRelayFixture(t, 0)
	var group model.NodeGroup
	if err := f.db.First(&group).Error; err != nil {
		t.Fatal(err)
	}
	// 第一个手动节点改成指向中转一入口（管理节点填域名 relay.example.com，
	// 手动节点填解析出的 IP，靠域名解析对照匹配）
	resolveCache.Lock()
	resolveCache.entries = nil
	resolveCache.Unlock()
	orig := resolveHost
	resolveHost = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "relay.example.com" {
			return []netip.Addr{netip.MustParseAddr("23.236.75.55")}, nil
		}
		return nil, fmt.Errorf("no such host")
	}
	t.Cleanup(func() { resolveHost = orig })
	link1 := "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@23.236.75.55:30000?encryption=none&type=tcp&security=tls&sni=target.example.com#vmus-to-taxiu"
	if err := f.db.Model(&model.Node{}).Where("id = ?", f.manualID).
		UpdateColumns(map[string]any{"name": "vmus to taxiu", "address": "23.236.75.55:30000", "link": link1}).Error; err != nil {
		t.Fatal(err)
	}
	// 第二个中转节点 + 指向它的手动节点，目标同为 target.example.com:8443
	relay2 := model.Node{Name: "lyus", Address: "154.83.158.34", Kind: model.NodeManaged}
	relay2.NewToken()
	if err := f.db.Create(&relay2).Error; err != nil {
		t.Fatal(err)
	}
	manual2 := model.Node{Name: "lyus to taxiuisp", Address: "154.83.158.34:30000", Kind: model.NodeManual,
		Protocol: "vless",
		Link:     "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@154.83.158.34:30000?encryption=none&type=tcp&security=tls&sni=target.example.com#lyus-to-taxiuisp"}
	manual2.NewToken()
	if err := f.db.Create(&manual2).Error; err != nil {
		t.Fatal(err)
	}
	for _, nodeID := range []uint{relay2.ID, manual2.ID} {
		if err := f.db.Create(&model.NodeGroupMember{NodeID: nodeID, GroupID: group.ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewInboundService(f.db).Create(relay2.ID, InboundInput{
		Inbound: proxy.Inbound{Port: 30000, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"target.example.com","port":8443,"network":"tcp,udp"}`)},
		Enabled: true, RelayAuto: true, RelayPortStart: 32000,
	}); err != nil {
		t.Fatal(err)
	}
	ports1 := relayPortsByUser(f.config(t))
	resp, err := f.syncSvc.Sync(relay2.ID, proxy.Xray, proxy.SyncRequest{})
	if err != nil {
		t.Fatal(err)
	}
	ports2 := relayPortsByUser(resp.Config)
	if len(ports1) != 2 || len(ports2) != 2 {
		t.Fatalf("两个中转都应为两用户分配专属端口: %v / %v", ports1, ports2)
	}
	body, _, err := f.subSvc.Content(f.userA.SubToken, FormatLinks)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "@relay.example.com:"+itoa(int(ports1[f.userA.ID]))) {
		t.Fatalf("第一个手动节点应改写到中转一专属端口: %s", raw)
	}
	if !strings.Contains(string(raw), "@154.83.158.34:"+itoa(int(ports2[f.userA.ID]))) {
		t.Fatalf("第二个手动节点应改写到中转二专属端口: %s", raw)
	}
	// 两个中转 IP 都在设备数豁免列表里
	for _, ip := range []string{"23.236.75.55", "154.83.158.34"} {
		found := false
		for _, e := range resp.Config.ExemptIPs {
			if e.String() == ip {
				found = true
			}
		}
		if !found {
			t.Fatalf("豁免列表应含中转 IP %s: %v", ip, resp.Config.ExemptIPs)
		}
	}
}
