package service

import (
	"encoding/base64"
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
// 两用户端口不同、节点名不变；对应不上时不改写保持直连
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
	if got := relayPortsByUser(f.config(t)); len(got) != 0 {
		t.Fatalf("对应不上时不应下发专属端口: %v", got)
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
