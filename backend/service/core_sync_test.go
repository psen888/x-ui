package service

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"x-ui/backend/config"
	"x-ui/backend/model"
	"x-ui/proxy"
)

func TestOnlineElsewhere(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := NewCoreStatusStore()
	s.now = func() time.Time { return now }
	report := func(node uint, ips ...string) {
		o := proxy.UserOnline{UserID: 1}
		for _, ip := range ips {
			o.IPs = append(o.IPs, netip.MustParseAddr(ip))
		}
		s.Report(node, proxy.Xray, CoreStatus{Online: []proxy.UserOnline{o, {UserID: 2, IPs: o.IPs}}})
	}
	report(3, "4.4.4.4")
	now = now.Add(onlineIPWindow + time.Second)
	report(1, "1.1.1.1")
	report(2, "2.2.2.2", "3.3.3.3")
	report(4, "2.2.2.2")

	got := s.OnlineElsewhere(1, proxy.Xray, map[uint]bool{1: true})
	if len(got) != 1 || got[0].UserID != 1 || fmt.Sprint(got[0].IPs) != "[2.2.2.2 3.3.3.3]" {
		t.Fatalf("应去重，且不含请求方自己的、过期的和不限设备数的用户: %v", got)
	}
}

// TestConcurrentSync 多个节点同时上报、管理员同时改用户时，流量不丢，也不因数据库加锁而失败
func TestConcurrentSync(t *testing.T) {
	db, err := config.Database{Type: config.SQLite, Path: filepath.Join(t.TempDir(), "test.db")}.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Plan{}, &model.Setting{}, &model.PlanGroup{}, &model.Node{}, &model.NodeGroupMember{}, &model.CoreBatch{}, &model.Inbound{}, &model.RelayPort{}, &model.Certificate{}); err != nil {
		t.Fatal(err)
	}
	users, err := NewUserService(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	u, err := users.Create(UserInput{Username: "a", Role: model.RoleUser, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCoreSyncService(db, users, NewCoreStatusStore())

	const nodes, rounds = 8, 10
	var wg sync.WaitGroup
	for n := range nodes {
		wg.Go(func() {
			for i := range rounds {
				req := proxy.SyncRequest{Batch: fmt.Sprint(i), Traffic: []proxy.UserTraffic{{UserID: u.ID, Up: 1, Down: 2}}}
				if _, err := s.Sync(uint(n+1), proxy.Xray, req); err != nil {
					t.Errorf("同步: %v", err)
				}
			}
		})
	}
	wg.Go(func() {
		for i := range rounds {
			if _, err := users.Update(0, u.ID, UserInput{Username: "a", Remark: fmt.Sprint(i), Role: model.RoleUser, Enabled: true}); err != nil {
				t.Errorf("修改用户: %v", err)
			}
		}
	})
	wg.Wait()
	var got model.User
	if err := db.First(&got, u.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TrafficUp != nodes*rounds || got.TrafficDown != 2*nodes*rounds {
		t.Fatalf("流量应为 %d/%d，实际 %d/%d", nodes*rounds, 2*nodes*rounds, got.TrafficUp, got.TrafficDown)
	}
}

// TestRelayBoundUser 中转绑定用户：套餐不含本节点也下发到 RelayUsers 计流量（不进 Users，
// 不能用普通入站）；流量入账到该用户；用完后不再下发，内核据此停转发
func TestRelayBoundUser(t *testing.T) {
	db, err := config.Database{Type: config.SQLite, Path: filepath.Join(t.TempDir(), "test.db")}.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Plan{}, &model.Setting{}, &model.PlanGroup{}, &model.Node{}, &model.NodeGroup{}, &model.NodeGroupMember{}, &model.CoreBatch{}, &model.Inbound{}, &model.RelayPort{}, &model.Certificate{}); err != nil {
		t.Fatal(err)
	}
	users, err := NewUserService(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	plan := model.Plan{Name: "p", TrafficLimit: 1000, DeviceLimit: 1}
	if err := db.Create(&plan).Error; err != nil {
		t.Fatal(err)
	}
	u, err := users.Create(UserInput{Username: "relay", Role: model.RoleUser, Enabled: true, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	node := model.Node{Name: "n", Address: "127.0.0.1", Kind: model.NodeManaged}
	node.NewToken()
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inbounds := NewInboundService(db)
	dokodemo := InboundInput{
		Inbound: proxy.Inbound{Port: 20001, Protocol: proxy.DokodemoDoor, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{"address":"example.com","port":443,"network":"tcp"}`)},
		Enabled: true, UserID: u.ID,
	}
	rec, err := inbounds.Create(node.ID, dokodemo)
	if err != nil {
		t.Fatal(err)
	}
	if rec.UserID != u.ID {
		t.Fatalf("绑定用户应保存，实际 %d", rec.UserID)
	}
	dokodemoID := rec.ID
	// 绑不存在的用户拒绝；普通入站的 user_id 被清掉
	bad := dokodemo
	bad.Port, bad.UserID = 20002, 9999
	if _, err := inbounds.Create(node.ID, bad); err == nil {
		t.Fatal("绑定不存在的用户应拒绝")
	}
	vless := InboundInput{
		Inbound: proxy.Inbound{Port: 20003, Protocol: proxy.VLESS, Core: proxy.Xray,
			Transport: proxy.Transport{Type: proxy.TCP}, Security: proxy.Security{Type: proxy.SecurityNone},
			Settings: []byte(`{}`)},
		Enabled: true, UserID: u.ID,
	}
	if rec, err := inbounds.Create(node.ID, vless); err != nil || rec.UserID != 0 {
		t.Fatalf("普通入站不应绑定用户: %+v, %v", rec, err)
	}

	status := NewCoreStatusStore()
	s := NewCoreSyncService(db, users, status)
	status.Report(node.ID+100, proxy.Xray, CoreStatus{Online: []proxy.UserOnline{
		{UserID: u.ID, IPs: []netip.Addr{netip.MustParseAddr("7.7.7.7")}},
	}})
	resp, err := s.Sync(node.ID, proxy.Xray, proxy.SyncRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Online) != 1 || resp.Online[0].UserID != u.ID || fmt.Sprint(resp.Online[0].IPs) != "[7.7.7.7]" {
		t.Fatalf("中转节点应拿到绑定用户在其他节点的在线 IP 一起计设备数: %+v", resp.Online)
	}
	cfg := resp.Config
	if cfg == nil || len(cfg.Users) != 0 || len(cfg.RelayUsers) != 1 || cfg.RelayUsers[0].ID != u.ID {
		t.Fatalf("绑定用户应只出现在 RelayUsers: %+v", cfg)
	}
	// 中转侧限设备数：RelayUsers 必须带套餐 device_limit
	if cfg.RelayUsers[0].DeviceLimit != 1 {
		t.Fatalf("RelayUsers 应带 device_limit=1，实际 %d", cfg.RelayUsers[0].DeviceLimit)
	}
	found := false
	for _, in := range cfg.Inbounds {
		if in.Protocol == proxy.DokodemoDoor && in.UserID == u.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("中转入站应带 user_id 下发: %+v", cfg.Inbounds)
	}

	// 上报中转流量入账，用完后下次同步不再下发该用户
	resp, err = s.Sync(node.ID, proxy.Xray, proxy.SyncRequest{
		Revision: resp.Revision, Batch: "b1",
		Traffic: []proxy.UserTraffic{{UserID: u.ID, Up: 600, Down: 400}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got model.User
	if err := db.First(&got, u.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TrafficUp != 600 || got.TrafficDown != 400 {
		t.Fatalf("中转流量应入账: %d/%d", got.TrafficUp, got.TrafficDown)
	}
	if resp.Config == nil || len(resp.Config.RelayUsers) != 0 {
		t.Fatalf("流量用完后不应再下发绑定用户: %+v", resp.Config)
	}

	// 删除用户自动解绑
	if err := users.Delete(0, u.ID); err != nil {
		t.Fatal(err)
	}
	var in model.Inbound
	if err := db.First(&in, dokodemoID).Error; err != nil {
		t.Fatal(err)
	}
	if in.UserID != 0 {
		t.Fatalf("删除用户后中转应解绑，实际 %d", in.UserID)
	}
}

// TestExemptIPs 配置下发设备数豁免列表：管理节点地址（域名解析后）和
// 管理员手动节点地址（中转入口）都下发，外部节点不下发，重复地址去重。
// 两个不同中转指向同一目标时两个中转 IP 都要在列表里，
// 否则设备数 1 的用户经任一中转仍会撞限随机连不上
func TestExemptIPs(t *testing.T) {
	db, err := config.Database{Type: config.SQLite, Path: filepath.Join(t.TempDir(), "test.db")}.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Plan{}, &model.Setting{}, &model.PlanGroup{}, &model.Node{}, &model.NodeGroupMember{}, &model.CoreBatch{}, &model.Inbound{}, &model.RelayPort{}, &model.Certificate{}); err != nil {
		t.Fatal(err)
	}
	users, err := NewUserService(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	resolveCache.Lock()
	resolveCache.entries = nil
	resolveCache.Unlock()
	orig := resolveHost
	resolveHost = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "example.com" {
			return []netip.Addr{netip.MustParseAddr("6.6.6.6")}, nil
		}
		return nil, fmt.Errorf("no such host")
	}
	t.Cleanup(func() { resolveHost = orig })
	nodes := []model.Node{
		{Name: "relay", Address: "9.9.9.9", Kind: model.NodeManaged},
		{Name: "target", Address: "8.8.8.8", Kind: ""},
		{Name: "dup", Address: "9.9.9.9", Kind: model.NodeManaged},
		{Name: "domain", Address: "example.com", Kind: model.NodeManaged},
		{Name: "vmus to taxiu", Address: "23.236.75.55:10379", Kind: model.NodeManual,
			Link: "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@23.236.75.55:10379?encryption=none&type=tcp&security=tls#vmus"},
		{Name: "lyus to taxiuisp", Address: "154.83.158.34:10379", Kind: model.NodeManual,
			Link: "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@154.83.158.34:10379?encryption=none&type=tcp&security=tls#lyus"},
		{Name: "external", Address: "5.5.5.5", Kind: model.NodeExternal,
			Link: "vless://3f2a0a52-6f0e-4c57-9b7c-0d6c2f7e5a11@5.5.5.5:443?encryption=none&type=tcp&security=tls#ext"},
	}
	for i := range nodes {
		nodes[i].NewToken()
		if err := db.Create(&nodes[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	s := NewCoreSyncService(db, users, NewCoreStatusStore())
	resp, err := s.Sync(nodes[1].ID, proxy.Xray, proxy.SyncRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Addr{netip.MustParseAddr("6.6.6.6"), netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9"), netip.MustParseAddr("23.236.75.55"), netip.MustParseAddr("154.83.158.34")}
	if resp.Config == nil || fmt.Sprint(resp.Config.ExemptIPs) != fmt.Sprint(want) {
		t.Fatalf("豁免列表应为 %v，实际 %+v", want, resp.Config)
	}
}
