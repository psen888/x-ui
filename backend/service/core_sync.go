package service

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"unicode/utf8"

	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

var ErrSyncInvalid = errors.New("同步内容不合法")

const (
	syncFieldMaxLen    = 64
	syncErrorMaxLen    = 500
	syncTrafficMaxByte = 1 << 50 // 一个用户一批流量的上限，防止累加溢出
)

// CoreSyncService 处理内核的同步：流量入账，生成它应运行的配置，汇总在线 IP
type CoreSyncService struct {
	db     *gorm.DB
	users  *UserService
	status *CoreStatusStore
}

func NewCoreSyncService(db *gorm.DB, users *UserService, status *CoreStatusStore) *CoreSyncService {
	return &CoreSyncService{db: db, users: users, status: status}
}

func (s *CoreSyncService) Sync(nodeID uint, core proxy.Core, req proxy.SyncRequest) (*proxy.SyncResponse, error) {
	if err := s.validate(req); err != nil {
		return nil, err
	}
	// 先入账再生成配置，刚用完流量的用户随即移出
	if err := s.addTraffic(nodeID, core, req.Batch, req.Traffic); err != nil {
		return nil, err
	}
	for i := range req.Errors {
		req.Errors[i].Msg = truncateRunes(req.Errors[i].Msg, syncErrorMaxLen)
	}
	s.status.Report(nodeID, core, CoreStatus{Version: req.Version, Online: req.Online, Errors: req.Errors})

	cfg, err := s.config(nodeID, core)
	if err != nil {
		return nil, err
	}
	revision, err := cfg.Revision()
	if err != nil {
		return nil, err
	}
	limited := make(map[uint]bool)
	// 中转绑定/专属端口用户在中转侧限设备数，也要拿到其他节点的在线 IP 一起计数，
	// 即使套餐不含本节点、只出现在 RelayUsers 里
	for _, u := range slices.Concat(cfg.Users, cfg.RelayUsers) {
		if u.DeviceLimit > 0 {
			limited[u.ID] = true
		}
	}
	resp := &proxy.SyncResponse{Revision: revision, Online: filterExemptOnline(s.status.OnlineElsewhere(nodeID, core, limited), cfg.ExemptIPs)}
	if revision != req.Revision {
		resp.Config = cfg
	}
	return resp, nil
}

func (s *CoreSyncService) validate(req proxy.SyncRequest) error {
	if utf8.RuneCountInString(req.Version) > syncFieldMaxLen || len(req.Batch) > syncFieldMaxLen || (len(req.Traffic) > 0) != (req.Batch != "") {
		return ErrSyncInvalid
	}
	for _, t := range req.Traffic {
		if t.Up < 0 || t.Down < 0 || t.Up > syncTrafficMaxByte || t.Down > syncTrafficMaxByte {
			return ErrSyncInvalid
		}
	}
	return nil
}

// addTraffic 把一批流量累加到用户，同一批只入账一次。事务以写操作开始，同一内核的并发请求因此依次执行
func (s *CoreSyncService) addTraffic(nodeID uint, core proxy.Core, batch string, traffic []proxy.UserTraffic) error {
	if len(traffic) == 0 {
		return nil
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		key := model.CoreBatch{NodeID: nodeID, Core: string(core)}
		res := tx.Model(&model.CoreBatch{}).Where(&key).Where("batch <> ?", batch).Update("batch", batch)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var count int64
			if err := tx.Model(&model.CoreBatch{}).Where(&key).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return nil
			}
			key.Batch = batch
			if err := tx.Create(&key).Error; err != nil {
				return err
			}
		}
		for _, t := range traffic {
			err := tx.Model(&model.User{}).Where("id = ?", t.UserID).UpdateColumns(map[string]any{
				"traffic_up":   gorm.Expr("traffic_up + ?", t.Up),
				"traffic_down": gorm.Expr("traffic_down + ?", t.Down),
			}).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// exemptIPs 返回设备数豁免的来源 IP：全部管理节点地址（域名解析后下发），
// 加上管理员手动建的节点地址。经中转到达目标入站的连接来源 IP 是中转机 IP，
// 内核据此不占用户设备数名额。两个不同中转指向同一目标时，两个中转 IP 都要
// 在列表里；中转机只建了手动节点（地址即中转入口）或管理节点填域名时，
// 只认管理节点 IP 字面量会漏掉它们，设备数 1 的用户仍会随机连不上。
// 外部订阅节点地址不可信，不下发
func (s *CoreSyncService) exemptIPs() ([]netip.Addr, error) {
	var nodes []model.Node
	err := s.db.Select("name", "address", "kind", "link").
		Where("kind = ? OR kind = '' OR kind = ?", model.NodeManaged, model.NodeManual).
		Order("id").Find(&nodes).Error
	if err != nil {
		return nil, err
	}
	seen := make(map[netip.Addr]bool)
	var ips []netip.Addr
	add := func(host string) {
		for _, ip := range resolvedIPs(host) {
			if !seen[ip] {
				seen[ip] = true
				ips = append(ips, ip)
			}
		}
	}
	for _, n := range nodes {
		if n.Managed() {
			add(n.Address)
			continue
		}
		// 手动节点地址是中转入口（IP:端口），以链接里的 endpoint 为准
		if e, err := endpointForNode(n.Name, n.Link); err == nil {
			add(e.Address)
		} else if host, _, err := net.SplitHostPort(n.Address); err == nil {
			add(host)
		} else {
			add(n.Address)
		}
	}
	slices.SortFunc(ips, func(a, b netip.Addr) int { return a.Compare(b) })
	return ips, nil
}

// filterExemptOnline 从跨节点在线 IP 中去掉豁免 IP（旧内核仍会把中转机 IP 当在线上报）
func filterExemptOnline(online []proxy.UserOnline, exempt []netip.Addr) []proxy.UserOnline {
	if len(exempt) == 0 {
		return online
	}
	set := make(map[netip.Addr]bool, len(exempt))
	for _, ip := range exempt {
		set[ip] = true
	}
	out := online[:0]
	for _, o := range online {
		o.IPs = slices.DeleteFunc(o.IPs, func(ip netip.Addr) bool { return set[ip.Unmap()] })
		if len(o.IPs) > 0 {
			out = append(out, o)
		}
	}
	return out
}

// config 生成节点上由 core 运行的全部内容，各列表按 ID 升序，内容不变时 Revision 不变
func (s *CoreSyncService) config(nodeID uint, core proxy.Core) (*proxy.NodeConfig, error) {
	cfg := &proxy.NodeConfig{Inbounds: []proxy.NodeInbound{}, Certificates: []proxy.Certificate{}, Users: []proxy.NodeUser{}}
	exempt, err := s.exemptIPs()
	if err != nil {
		return nil, err
	}
	cfg.ExemptIPs = exempt
	var rows []model.Inbound
	err = s.db.Where("node_id = ? AND core = ? AND enabled = ?", nodeID, string(core), true).Order("id").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	var certIDs []uint
	var relayUserIDs []uint
	// 自动中转先记下，等用户列表生成后再展开为每用户一个专属端口入站
	type autoRelay struct {
		row    *model.Inbound
		record *InboundRecord
	}
	var autoRelays []autoRelay
	for i := range rows {
		r, err := newInboundRecord(&rows[i])
		if err != nil {
			return nil, err
		}
		if r.Protocol == proxy.DokodemoDoor && r.RelayAuto {
			// 共享端口不下发，避免绕过按用户统计；只监听各用户的专属端口
			autoRelays = append(autoRelays, autoRelay{&rows[i], r})
			continue
		}
		cfg.Inbounds = append(cfg.Inbounds, proxy.NodeInbound{ID: r.ID, UserID: r.UserID, Inbound: r.Inbound})
		if r.Protocol == proxy.DokodemoDoor && r.UserID != 0 {
			relayUserIDs = append(relayUserIDs, r.UserID)
		}
		if rows[i].CertificateID != 0 {
			certIDs = append(certIDs, rows[i].CertificateID)
		}
	}
	if len(certIDs) > 0 {
		var certs []model.Certificate
		if err := s.db.Select("id", "cert_pem", "key_pem").Where("id IN ?", certIDs).Order("id").Find(&certs).Error; err != nil {
			return nil, err
		}
		for _, c := range certs {
			cfg.Certificates = append(cfg.Certificates, proxy.Certificate{ID: c.ID, CertPEM: c.CertPEM, KeyPEM: c.KeyPEM})
		}
	}

	groups := s.db.Model(&model.NodeGroupMember{}).Select("group_id").Where("node_id = ?", nodeID)
	plans := s.db.Model(&model.PlanGroup{}).Select("plan_id").Where("group_id IN (?)", groups)
	users := s.db.Model(&model.User{}).Joins("LEFT JOIN plans ON plans.id = users.plan_id").
		Select("users.id, users.uuid, plans.speed_limit AS speed_mbps, plans.device_limit").
		Where("users.plan_id IN (?)", plans).Order("users.id")
	if err = s.users.whereStatus(users, model.UserActive, s.users.now()).Scan(&cfg.Users).Error; err != nil {
		return nil, err
	}
	// 展开自动中转：为每个有权用户分配专属端口，只下发当前可用用户的端口，
	// 禁用/到期/流量用完的用户端口不监听（停转发），分配记录保留待恢复
	if len(autoRelays) > 0 {
		active := make(map[uint]bool, len(cfg.Users))
		for _, u := range cfg.Users {
			active[u.ID] = true
		}
		for _, ar := range autoRelays {
			// 目标是本面板管理入站时也分配专属端口：中转侧只限设备数
			// （RelayDeviceOnly，不计流量），流量只在目标入站按凭据用户
			// 统计一次；走共享端口则中转侧区分不了用户、不限设备
			ownTarget := relayOwnTarget(s.db, ar.row)
			entitled, err := relayEntitledUserIDs(s.db, ar.row)
			if err != nil {
				return nil, err
			}
			if len(entitled) == 0 {
				if ownTarget || !relayMatched(s.db, ar.row) {
					// 对应不到目标手动节点（或自有目标但无有权用户）：
					// 不分配专属端口，但共享端口保持原转发可用（不统计、
					// 不限设备），不能让原有节点失效；界面有未生效提示
					cfg.Inbounds = append(cfg.Inbounds, proxy.NodeInbound{ID: ar.record.ID, Inbound: ar.record.Inbound})
				}
				continue
			}
			ports, err := ensureRelayPorts(s.db, ar.row, entitled)
			if err != nil {
				return nil, err
			}
			for _, userID := range entitled {
				if !active[userID] {
					continue
				}
				alloc := ports[userID]
				in := ar.record.Inbound
				in.Port = alloc.Port
				cfg.Inbounds = append(cfg.Inbounds, proxy.NodeInbound{
					ID: relayInboundID(alloc.ID), UserID: userID, RelayDeviceOnly: ownTarget, Inbound: in,
				})
				relayUserIDs = append(relayUserIDs, userID)
			}
		}
	}
	if len(relayUserIDs) > 0 {
		// 中转绑定的用户即使套餐不含本节点也要下发计流量，但不能因此能用普通入站，
		// 所以单独放 RelayUsers；已在 Users 中的不重复。用户不可用时不下发，
		// 内核据此停止中转转发（与普通入站无法认证一致），流量入账后超额的用户下次同步即被移出
		inUsers := make(map[uint]bool, len(cfg.Users))
		for _, u := range cfg.Users {
			inUsers[u.ID] = true
		}
		relay := s.db.Model(&model.User{}).Joins("LEFT JOIN plans ON plans.id = users.plan_id").
			Select("users.id, users.uuid, plans.speed_limit AS speed_mbps, plans.device_limit").
			Where("users.id IN ?", relayUserIDs).Order("users.id")
		var relayUsers []proxy.NodeUser
		if err = s.users.whereStatus(relay, model.UserActive, s.users.now()).Scan(&relayUsers).Error; err != nil {
			return nil, err
		}
		for _, u := range relayUsers {
			if !inUsers[u.ID] {
				cfg.RelayUsers = append(cfg.RelayUsers, u)
			}
		}
	}
	return cfg, nil
}
