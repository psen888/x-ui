package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

// 自动按用户统计的中转：管理员只建一个 dokodemo 入站并开启 RelayAuto，
// 系统为每个有权用户分配专属端口（持久化、稳定），内核在这些端口上监听并
// 按绑定用户计流量；用户订阅里与中转目标地址:端口一致、或与中转节点地址:
// 中转入站端口一致（用户此前手动指向中转）的手动/外部节点，自动改指向
// 中转节点地址和该用户的专属端口，用户无感。
// 有权 = 用户套餐同时包含中转所在节点和目标手动/外部节点（经分组）。
// 找不到匹配的手动/外部节点时不分配、不改写，共享端口保持原转发可用，
// 界面给出未生效提示。

// relayTarget 返回中转入站的目标地址和端口，解析失败时 ok 为 false
func relayTarget(settings json.RawMessage) (address string, port uint16, ok bool) {
	var s proxy.DokodemoSettings
	if err := json.Unmarshal(settings, &s); err != nil || s.Address == "" || s.Port == 0 {
		return "", 0, false
	}
	return s.Address, s.Port, true
}

// sameHost 比较两个主机名或 IP：域名不区分大小写和末尾的点，IP 按数值比较
func sameHost(a, b string) bool {
	a = strings.TrimSuffix(strings.TrimSpace(a), ".")
	b = strings.TrimSuffix(strings.TrimSpace(b), ".")
	if ia, err := netip.ParseAddr(a); err == nil {
		ib, err := netip.ParseAddr(b)
		return err == nil && ia.Unmap() == ib.Unmap()
	}
	return strings.EqualFold(a, b)
}

// resolveHost 解析域名到 IP，测试中可替换；结果带缓存，
// 配置生成每 10 秒一次，不能每次都查 DNS
var resolveHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if ip, ok := netip.AddrFromSlice(a.IP); ok {
			ips = append(ips, ip.Unmap())
		}
	}
	return ips, nil
}

var resolveCache struct {
	sync.Mutex
	entries map[string]struct {
		ips     []netip.Addr
		expires time.Time
	}
}

// resolvedIPs 返回主机对应的 IP：IP 字面量直接返回，域名查 DNS（缓存 5 分钟，
// 失败缓存空结果 1 分钟避免反复等超时）。中转机在面板填域名、手动节点填 IP 时，
// 靠它把两者对照上，也让域名形式的管理节点地址能进设备数豁免列表
func resolvedIPs(host string) []netip.Addr {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if host == "" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	resolveCache.Lock()
	if e, ok := resolveCache.entries[host]; ok && time.Now().Before(e.expires) {
		resolveCache.Unlock()
		return e.ips
	}
	resolveCache.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	ips, err := resolveHost(ctx, host)
	cancel()
	ttl := 5 * time.Minute
	if err != nil {
		ips, ttl = nil, time.Minute
	}
	resolveCache.Lock()
	if resolveCache.entries == nil {
		resolveCache.entries = make(map[string]struct {
			ips     []netip.Addr
			expires time.Time
		})
	}
	resolveCache.entries[host] = struct {
		ips     []netip.Addr
		expires time.Time
	}{ips, time.Now().Add(ttl)}
	resolveCache.Unlock()
	return ips
}

// sameHostResolved 在 sameHost 基础上再按域名解析结果对照（域名 vs IP）
func sameHostResolved(a, b string) bool {
	if sameHost(a, b) {
		return true
	}
	ia, ib := resolvedIPs(a), resolvedIPs(b)
	for _, x := range ia {
		for _, y := range ib {
			if x == y {
				return true
			}
		}
	}
	return false
}

// relayMatch 判断手动/外部节点 endpoint 是否对应某个自动中转入站，两种都认：
// 地址:端口 = 中转目标地址:目标端口（订阅原为直连目标），或
// 地址:端口 = 中转节点地址:中转入站端口（用户此前已手动指向中转共享端口）
func relayMatch(address string, port uint16, relayNodeAddress string, row *model.Inbound) bool {
	targetAddress, targetPort, ok := relayTarget(json.RawMessage(row.Settings))
	if !ok {
		return false
	}
	if port == targetPort && sameHostResolved(address, targetAddress) {
		return true
	}
	return relayNodeAddress != "" && port == row.Port && sameHostResolved(address, relayNodeAddress)
}

// matchingManualNodes 返回与自动中转入站对应的手动/外部节点（见 relayMatch）
func matchingManualNodes(db *gorm.DB, row *model.Inbound) ([]model.Node, error) {
	if _, _, ok := relayTarget(json.RawMessage(row.Settings)); !ok {
		return nil, nil
	}
	var relayNode model.Node
	relayAddress := ""
	if err := db.Select("address").First(&relayNode, row.NodeID).Error; err == nil {
		relayAddress = relayNode.Address
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	var nodes []model.Node
	if err := db.Where("kind IN ?", []string{model.NodeManual, model.NodeExternal}).Find(&nodes).Error; err != nil {
		return nil, err
	}
	var matched []model.Node
	for _, n := range nodes {
		e, err := endpointForNode(n.Name, n.Link)
		if err != nil {
			continue
		}
		if relayMatch(e.Address, e.Port, relayAddress, row) {
			matched = append(matched, n)
		}
	}
	return matched, nil
}

// relayEntitledPlans 返回同时包含中转节点和任一匹配目标节点（经分组）的套餐 ID
func relayEntitledPlans(db *gorm.DB, relayNodeID uint, matched []model.Node) (map[uint]bool, error) {
	if len(matched) == 0 {
		return nil, nil
	}
	plansOf := func(nodeIDs []uint) (map[uint]bool, error) {
		groups := db.Model(&model.NodeGroupMember{}).Select("group_id").Where("node_id IN ?", nodeIDs)
		var planIDs []uint
		if err := db.Model(&model.PlanGroup{}).Where("group_id IN (?)", groups).Pluck("plan_id", &planIDs).Error; err != nil {
			return nil, err
		}
		set := make(map[uint]bool, len(planIDs))
		for _, id := range planIDs {
			set[id] = true
		}
		return set, nil
	}
	relayPlans, err := plansOf([]uint{relayNodeID})
	if err != nil {
		return nil, err
	}
	matchedIDs := make([]uint, len(matched))
	for i, n := range matched {
		matchedIDs[i] = n.ID
	}
	targetPlans, err := plansOf(matchedIDs)
	if err != nil {
		return nil, err
	}
	entitled := make(map[uint]bool)
	for id := range relayPlans {
		if targetPlans[id] {
			entitled[id] = true
		}
	}
	return entitled, nil
}

// relayEntitledUserIDs 返回有权使用该自动中转的全部用户（不看状态，
// 不可用用户的端口保留但不下发，恢复后端口不变）
func relayEntitledUserIDs(db *gorm.DB, row *model.Inbound) ([]uint, error) {
	matched, err := matchingManualNodes(db, row)
	if err != nil {
		return nil, err
	}
	plans, err := relayEntitledPlans(db, row.NodeID, matched)
	if err != nil || len(plans) == 0 {
		return nil, err
	}
	planIDs := make([]uint, 0, len(plans))
	for id := range plans {
		planIDs = append(planIDs, id)
	}
	var userIDs []uint
	err = db.Model(&model.User{}).Where("plan_id IN ?", planIDs).Order("id").Pluck("id", &userIDs).Error
	return userIDs, err
}

// relayOwnTarget 判断中转目标是不是本面板管理节点的入站，且匹配的手动节点
// 链接凭据是本面板某个用户的 UUID。这种情况目标入站会按凭据所属用户计流量：
// 若中转再用专属端口计一次，就会串账（凭据是 A 的、B 用也记到 A）且双倍计数。
// 处理方式：订阅把凭据换成使用者本人的 UUID 并改走专属端口，流量只在目标
// 入站按本人统计一次；专属端口在中转侧只限设备数、不计流量（RelayDeviceOnly），
// 否则共享端口区分不了用户、设备数限制对经中转的连接不生效。
func relayOwnTarget(db *gorm.DB, row *model.Inbound) bool {
	targetAddress, targetPort, ok := relayTarget(json.RawMessage(row.Settings))
	if !ok {
		return false
	}
	var nodes []model.Node
	if err := db.Where("kind = ?", model.NodeManaged).Find(&nodes).Error; err != nil {
		return false
	}
	own := false
	for _, n := range nodes {
		if !sameHost(n.Address, targetAddress) {
			continue
		}
		var count int64
		if err := db.Model(&model.Inbound{}).
			Where("node_id = ? AND port = ? AND enabled = ? AND protocol <> ?",
				n.ID, targetPort, true, string(proxy.DokodemoDoor)).
			Count(&count).Error; err == nil && count > 0 {
			own = true
			break
		}
	}
	if !own {
		return false
	}
	matched, err := matchingManualNodes(db, row)
	if err != nil {
		return false
	}
	for _, n := range matched {
		e, err := endpointForNode(n.Name, n.Link)
		if err != nil || e.UUID == "" {
			continue
		}
		switch e.Protocol {
		case proxy.VLESS, proxy.VMess, proxy.Trojan:
		default:
			continue
		}
		var count int64
		if err := db.Model(&model.User{}).Where("uuid = ?", e.UUID).Count(&count).Error; err == nil && count > 0 {
			return true
		}
	}
	return false
}

// relayMatched 判断自动中转能否对应到手动/外部节点，供界面提示
func relayMatched(db *gorm.DB, row *model.Inbound) bool {
	matched, err := matchingManualNodes(db, row)
	return err == nil && len(matched) > 0
}

// fillRelayPortSummaries 用一次聚合查询补上各自动中转入站已分配专属端口的
// 数量与最小/最大端口，供界面提示安全组/防火墙要放行的范围；
// 非自动中转不计算，无分配时保持 0
func fillRelayPortSummaries(db *gorm.DB, records []*InboundRecord) error {
	byID := make(map[uint]*InboundRecord)
	var ids []uint
	for _, r := range records {
		if r.RelayAuto {
			byID[r.ID] = r
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []struct {
		InboundID uint
		Count     int
		MinPort   uint16
		MaxPort   uint16
	}
	err := db.Model(&model.RelayPort{}).
		Select("inbound_id, COUNT(*) AS count, MIN(port) AS min_port, MAX(port) AS max_port").
		Where("inbound_id IN ?", ids).
		Group("inbound_id").
		Scan(&rows).Error
	if err != nil {
		return err
	}
	for _, row := range rows {
		if r := byID[row.InboundID]; r != nil {
			r.RelayPortCount, r.RelayPortMin, r.RelayPortMax = row.Count, row.MinPort, row.MaxPort
		}
	}
	return nil
}

// ensureRelayPorts 为 userIDs 分配（或读取已分配的）专属端口，返回 userID -> 分配记录。
// 已分配的端口永不改变；新端口从起始端口起找空闲的，避开节点上全部入站端口
// 和其他中转的专属端口。已删除用户的分配会被清理释放端口。
func ensureRelayPorts(db *gorm.DB, row *model.Inbound, userIDs []uint) (map[uint]model.RelayPort, error) {
	var existing []model.RelayPort
	if err := db.Where("inbound_id = ?", row.ID).Find(&existing).Error; err != nil {
		return nil, err
	}
	byUser := make(map[uint]model.RelayPort, len(existing))
	for _, p := range existing {
		byUser[p.UserID] = p
	}
	var missing []uint
	for _, id := range userIDs {
		if _, ok := byUser[id]; !ok {
			missing = append(missing, id)
		}
	}
	// 清理已删除用户的分配
	var stale []uint
	if len(existing) > 0 {
		ids := make([]uint, len(existing))
		for i, p := range existing {
			ids[i] = p.UserID
		}
		var alive []uint
		if err := db.Model(&model.User{}).Where("id IN ?", ids).Pluck("id", &alive).Error; err != nil {
			return nil, err
		}
		aliveSet := make(map[uint]bool, len(alive))
		for _, id := range alive {
			aliveSet[id] = true
		}
		for _, p := range existing {
			if !aliveSet[p.UserID] {
				stale = append(stale, p.ID)
				delete(byUser, p.UserID)
			}
		}
	}
	if len(missing) == 0 && len(stale) == 0 {
		return byUser, nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if len(stale) > 0 {
			if err := tx.Delete(&model.RelayPort{}, stale).Error; err != nil {
				return err
			}
		}
		used := make(map[uint16]bool)
		var inboundPorts []uint16
		if err := tx.Model(&model.Inbound{}).Where("node_id = ?", row.NodeID).Pluck("port", &inboundPorts).Error; err != nil {
			return err
		}
		for _, p := range inboundPorts {
			used[p] = true
		}
		var relayPorts []uint16
		if err := tx.Model(&model.RelayPort{}).Where("node_id = ?", row.NodeID).Pluck("port", &relayPorts).Error; err != nil {
			return err
		}
		for _, p := range relayPorts {
			used[p] = true
		}
		start := int(row.RelayPortStart)
		if start == 0 {
			start = int(row.Port) + 1
		}
		next := start
		alloc := func() (uint16, error) {
			for i := 0; i < 65535; i++ {
				p := next
				next++
				if next > 65535 {
					next = 1024
				}
				if p >= 1 && p <= 65535 && !used[uint16(p)] {
					used[uint16(p)] = true
					return uint16(p), nil
				}
			}
			return 0, errors.New("中转专属端口已用完")
		}
		for _, userID := range missing {
			// 并发分配时同一用户可能已被别人建好，直接复用
			var found model.RelayPort
			err := tx.Where("inbound_id = ? AND user_id = ?", row.ID, userID).First(&found).Error
			if err == nil {
				byUser[userID] = found
				used[found.Port] = true
				continue
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			for attempt := 0; attempt < 100; attempt++ {
				port, err := alloc()
				if err != nil {
					return err
				}
				rec := model.RelayPort{NodeID: row.NodeID, InboundID: row.ID, UserID: userID, Port: port}
				if err := tx.Create(&rec).Error; err != nil {
					// 端口被并发占用或该用户已被并发分配，重新读取判断
					var again model.RelayPort
					if e := tx.Where("inbound_id = ? AND user_id = ?", row.ID, userID).First(&again).Error; e == nil {
						byUser[userID] = again
						break
					}
					continue
				}
				byUser[userID] = rec
				break
			}
			if _, ok := byUser[userID]; !ok {
				return errors.New("中转专属端口分配失败")
			}
		}
		return nil
	})
	return byUser, err
}

// relayInboundID 是自动中转专属端口在内核配置中的合成入站 ID，
// 与普通入站 ID 区分，避免冲突；错误上报里出现时面板忽略未知 ID
func relayInboundID(allocID uint) uint { return 1_000_000_000 + allocID }

// rewriteEndpointHost 把手动/外部节点 endpoint 改指向中转地址和专属端口，
// 节点名、凭据、SNI 等不变；原始链接同步改写，通用链接格式输出改写后的地址
func rewriteEndpointHost(e *endpoint, address string, port uint16) {
	e.Address = address
	e.Port = port
	e.hy2.ports = "" // 端口跳跃与专属端口冲突，改走单端口
	if e.rawLink == "" {
		return
	}
	if strings.HasPrefix(e.rawLink, "vmess://") {
		if v, err := decodeVMess(e.rawLink); err == nil {
			if _, isURLForm := v["add"]; isURLForm {
				v["add"] = address
				v["port"] = strconv.Itoa(int(port))
				if e.UUID != "" {
					v["id"] = e.UUID
				}
				if b, err := json.Marshal(v); err == nil {
					e.rawLink = "vmess://" + base64.StdEncoding.EncodeToString(b)
					return
				}
			}
		}
		// URL 形式的 vmess 走下面的通用改写
	}
	u, err := url.Parse(e.rawLink)
	if err != nil {
		return
	}
	u.Host = net.JoinHostPort(address, strconv.Itoa(int(port)))
	if e.UUID != "" && u.User != nil {
		u.User = url.User(e.UUID)
	}
	q := u.Query()
	q.Del("mport")
	q.Del("ports")
	u.RawQuery = q.Encode()
	e.rawLink = u.String()
}
