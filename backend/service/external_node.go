package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

var (
	ErrExternalURLInvalid = errors.New("订阅地址无效，仅支持 http/https，且不能指向内网地址")
	ErrExternalFetch      = errors.New("拉取外部订阅失败")
	ErrExternalEmpty      = errors.New("外部订阅里没有可识别的节点")
	ErrExternalTooMany    = errors.New("外部订阅节点数超过上限，已取消同步，旧节点未改动")
)

const (
	maxExternalBody = 4 << 20 // 4 MiB
	maxImportNodes  = 500
	externalTimeout = 15 * time.Second
	maxRedirects    = 5
)

// SkippedDetail 是一条被跳过的节点明细，Reason 为机器可读原因，前端翻译展示
type SkippedDetail struct {
	Name     string `json:"name,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Reason   string `json:"reason"` // unsupported_protocol / parse_failed / duplicate
}

// 跳过明细最多返回条数，Skipped 总数不受影响
const maxSkippedDetails = 20

// ImportResult 是一次手动添加/外部导入/同步的结果
type ImportResult struct {
	Added   int             `json:"added"`
	Removed int             `json:"removed"`
	Kept    int             `json:"kept"`
	Skipped int             `json:"skipped"`
	Details []SkippedDetail `json:"skipped_details,omitempty"`
}

// addSkipped 记一条跳过：总数加一，明细未满时附上
func (r *ImportResult) addSkipped(d SkippedDetail) {
	r.Skipped++
	if len(r.Details) < maxSkippedDetails {
		r.Details = append(r.Details, d)
	}
}

// skipDetailForLink 按链接生成跳过明细：不支持的协议与解析失败分开
func skipDetailForLink(link string) SkippedDetail {
	scheme, name := linkSchemeName(link)
	reason := "parse_failed"
	if !supportedScheme(scheme) {
		reason = "unsupported_protocol"
	}
	return SkippedDetail{Name: name, Protocol: scheme, Reason: reason}
}

// ManualNodeInput 是手动添加节点的请求：多行分享链接
type ManualNodeInput struct {
	Links    string `json:"links"`
	Name     string `json:"name"` // 仅单条链接时生效，为空取链接名称
	GroupIDs []uint `json:"group_ids"`
}

// ExternalSubInput 是外部订阅导入/同步的请求
type ExternalSubInput struct {
	URL      string `json:"url"`
	GroupIDs []uint `json:"group_ids"`
}

// SubUserinfo 是源站 Subscription-Userinfo 响应头里的流量信息，字节数，Expire 为时间戳秒
type SubUserinfo struct {
	Upload   int64 `json:"upload"`
	Download int64 `json:"download"`
	Total    int64 `json:"total"`
	Expire   int64 `json:"expire"`
}

// parseSubUserinfo 解析 "upload=..; download=..; total=..; expire=.."，
// 无有效字段时返回 nil；负数和无法解析的值忽略
func parseSubUserinfo(header string) *SubUserinfo {
	info := &SubUserinfo{}
	found := false
	for _, part := range strings.Split(header, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "upload":
			info.Upload, found = n, true
		case "download":
			info.Download, found = n, true
		case "total":
			info.Total, found = n, true
		case "expire":
			info.Expire, found = n, true
		}
	}
	if !found {
		return nil
	}
	return info
}

// fetchExternal 拉取订阅内容及流量信息（源站没给时为 nil），变量便于测试替换
var fetchExternal = fetchExternalSSRF

// AddManual 批量添加手动节点，名称冲突自动改名
func (s *NodeService) AddManual(in ManualNodeInput) (*ImportResult, error) {
	var parsed []*parsedLink
	result := &ImportResult{}
	for _, line := range strings.Split(in.Links, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p, err := parseShareLink(line)
		if err != nil {
			result.addSkipped(skipDetailForLink(line))
			continue
		}
		parsed = append(parsed, p)
	}
	if len(parsed) == 0 {
		return nil, ErrLinkInvalid
	}
	if len(parsed) > maxImportNodes {
		return nil, fmt.Errorf("一次最多添加 %d 个节点", maxImportNodes)
	}
	if name := strings.TrimSpace(in.Name); name != "" && len(parsed) == 1 {
		parsed[0].Name = name
	}
	groupIDs := slices.Compact(slices.Sorted(slices.Values(in.GroupIDs)))
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := checkGroupsExist(tx, groupIDs); err != nil {
			return err
		}
		names, err := allNodeNames(tx)
		if err != nil {
			return err
		}
		sortOrder, err := nextSortOrder(tx)
		if err != nil {
			return err
		}
		for _, p := range parsed {
			node := model.Node{
				Name: uniqueNodeName(names, p.Name, p.Protocol), Address: p.Address,
				Kind: model.NodeManual, Link: p.Link, Protocol: string(p.Protocol),
				SourceKey: p.key(), SortOrder: sortOrder,
			}
			sortOrder++
			node.NewToken()
			if err := tx.Create(&node).Error; err != nil {
				return err
			}
			if err := s.setGroups(tx, node.ID, groupIDs); err != nil {
				return err
			}
			result.Added++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ImportExternal 导入或重新同步外部订阅：同 URL 已有的节点按身份保留（分组关系不变，
// 另把本次选中的分组并入），新增的加上，消失的删除。拉取或解析失败时不改动旧节点。
func (s *NodeService) ImportExternal(in ExternalSubInput) (*ImportResult, error) {
	subURL := strings.TrimSpace(in.URL)
	if err := validateExternalURL(subURL); err != nil {
		return nil, err
	}
	body, userinfo, err := fetchExternal(subURL)
	if err != nil {
		return nil, err
	}
	parsed, skippedDetails, err := parseSubscriptionBody(body)
	if err != nil {
		return nil, err
	}
	if len(parsed) == 0 {
		return nil, ErrExternalEmpty
	}
	if len(parsed) > maxImportNodes {
		// 不能截断后同步：截掉的旧节点会被当成已消失而删除
		return nil, fmt.Errorf("%w：%d 个，上限 %d 个", ErrExternalTooMany, len(parsed), maxImportNodes)
	}
	groupIDs := slices.Compact(slices.Sorted(slices.Values(in.GroupIDs)))
	result := &ImportResult{}
	for _, d := range skippedDetails {
		result.addSkipped(d)
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := checkGroupsExist(tx, groupIDs); err != nil {
			return err
		}
		var existing []model.Node
		if err := tx.Where("kind = ? AND source = ?", model.NodeExternal, subURL).Find(&existing).Error; err != nil {
			return err
		}
		// 同步时未选分组，新增节点继承该订阅已有节点的分组
		if len(groupIDs) == 0 && len(existing) > 0 {
			ids := make([]uint, len(existing))
			for i := range existing {
				ids[i] = existing[i].ID
			}
			current, err := s.groupIDs(tx, ids...)
			if err != nil {
				return err
			}
			for _, gs := range current {
				groupIDs = append(groupIDs, gs...)
			}
			groupIDs = slices.Compact(slices.Sorted(slices.Values(groupIDs)))
		}
		// 身份 = 链接 + 上游名称（同链接不同名是不同节点，全部保留）。
		// 旧节点的身份从存的链接现算（链接里是上游名，用户改名只改显示名），
		// 这样旧版本只按链接算的 SourceKey 也能平滑匹配，同步时顺带更新
		type oldNode struct {
			node    *model.Node
			key     string // 链接+上游名
			linkKey string // 仅链接
		}
		olds := make([]oldNode, len(existing))
		for i := range existing {
			o := oldNode{node: &existing[i], key: existing[i].SourceKey, linkKey: existing[i].SourceKey}
			if op, perr := parseShareLink(existing[i].Link); perr == nil {
				o.key, o.linkKey = op.key(), op.linkKey()
			}
			olds[i] = o
		}
		// 先去掉订阅内完全相同（链接+名称都同）的重复项
		seen := make(map[string]bool, len(parsed))
		var items []*parsedLink
		for _, p := range parsed {
			if seen[p.key()] {
				result.addSkipped(SkippedDetail{Name: p.Name, Protocol: string(p.Protocol), Reason: "duplicate"})
				continue
			}
			seen[p.key()] = true
			items = append(items, p)
		}
		// 配对：先按身份精确匹配；剩下的按同链接配对（上游改名时保留原节点
		// 的分组/顺序/用户改名），同链接多节点时按双方顺序一一配对，
		// 多出的上游算新增、多出的旧节点算删除
		matched := make(map[*parsedLink]*model.Node, len(items))
		usedOld := make(map[uint]bool, len(olds))
		byKey := make(map[string]*oldNode, len(olds))
		for i := range olds {
			if _, dup := byKey[olds[i].key]; !dup {
				byKey[olds[i].key] = &olds[i]
			}
		}
		for _, p := range items {
			if o, ok := byKey[p.key()]; ok && !usedOld[o.node.ID] {
				matched[p], usedOld[o.node.ID] = o.node, true
			}
		}
		unmatchedByLink := make(map[string][]*oldNode)
		for i := range olds {
			if !usedOld[olds[i].node.ID] {
				unmatchedByLink[olds[i].linkKey] = append(unmatchedByLink[olds[i].linkKey], &olds[i])
			}
		}
		for _, p := range items {
			if matched[p] != nil {
				continue
			}
			if queue := unmatchedByLink[p.linkKey()]; len(queue) > 0 {
				matched[p], usedOld[queue[0].node.ID] = queue[0].node, true
				unmatchedByLink[p.linkKey()] = queue[1:]
			}
		}
		names, err := allNodeNames(tx)
		if err != nil {
			return err
		}
		sortOrder, err := nextSortOrder(tx)
		if err != nil {
			return err
		}
		var upstreamIDs []uint
		newIDs := make(map[uint]bool)
		for _, p := range items {
			key := p.key()
			if old := matched[p]; old != nil {
				upstreamIDs = append(upstreamIDs, old.ID)
				// 保留节点与分组；链接/地址/协议按订阅更新。名称：用户在面板改过
				// （与上次同步的订阅名不同）就保留用户的，只在没改过时跟随订阅改名
				name := old.Name
				if oldParsed, perr := parseShareLink(old.Link); perr == nil &&
					(oldParsed.Name == "" || old.Name == oldParsed.Name) {
					delete(names, old.Name)
					name = uniqueNodeName(names, p.Name, p.Protocol)
					names[name] = true
				}
				if err := tx.Model(old).Updates(map[string]any{
					"name": name, "address": p.Address, "link": p.Link, "protocol": string(p.Protocol),
					"source_key": key,
				}).Error; err != nil {
					return err
				}
				if len(groupIDs) > 0 {
					current, err := s.groupIDs(tx, old.ID)
					if err != nil {
						return err
					}
					merged := slices.Compact(slices.Sorted(slices.Values(append(current[old.ID], groupIDs...))))
					if err := s.setGroups(tx, old.ID, merged); err != nil {
						return err
					}
				}
				result.Kept++
				continue
			}
			node := model.Node{
				Name: uniqueNodeName(names, p.Name, p.Protocol), Address: p.Address,
				Kind: model.NodeExternal, Link: p.Link, Protocol: string(p.Protocol),
				Source: subURL, SourceKey: key, SortOrder: sortOrder,
			}
			sortOrder++
			node.NewToken()
			if err := tx.Create(&node).Error; err != nil {
				return err
			}
			if err := s.setGroups(tx, node.ID, groupIDs); err != nil {
				return err
			}
			upstreamIDs = append(upstreamIDs, node.ID)
			newIDs[node.ID] = true
			result.Added++
		}
		for i := range existing {
			if usedOld[existing[i].ID] {
				continue
			}
			if err := deleteNodeRows(tx, existing[i].ID); err != nil {
				return err
			}
			result.Removed++
		}
		// 源站给了流量信息时整组更新；没给时保留上次的值
		if userinfo != nil {
			if err := tx.Model(&model.Node{}).
				Where("kind = ? AND source = ?", model.NodeExternal, subURL).
				Updates(map[string]any{
					"sub_upload": userinfo.Upload, "sub_download": userinfo.Download,
					"sub_total": userinfo.Total, "sub_expire": userinfo.Expire,
				}).Error; err != nil {
				return err
			}
		}
		if len(existing) > 0 && len(newIDs) > 0 {
			return placeNewExternalNodes(tx, upstreamIDs, newIDs)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// placeNewExternalNodes 把同步新增的节点插到它在订阅中的相邻位置：
// 排在上一个订阅节点之后（没有则排在下一个之前），其余节点相对顺序不变，
// 这样用户手动排好的顺序不会因为同步新增节点被打乱到末尾
func placeNewExternalNodes(tx *gorm.DB, upstreamIDs []uint, newIDs map[uint]bool) error {
	var all []model.Node
	if err := tx.Order("sort_order").Order("id").Find(&all).Error; err != nil {
		return err
	}
	order := make([]uint, 0, len(all))
	for _, n := range all {
		if !newIDs[n.ID] {
			order = append(order, n.ID)
		}
	}
	indexOf := func(id uint) int {
		for i, x := range order {
			if x == id {
				return i
			}
		}
		return -1
	}
	for i, id := range upstreamIDs {
		if !newIDs[id] {
			continue
		}
		at := len(order)
		for j := i - 1; j >= 0; j-- {
			if k := indexOf(upstreamIDs[j]); k >= 0 {
				at = k + 1
				break
			}
		}
		if at == len(order) {
			for j := i + 1; j < len(upstreamIDs); j++ {
				if k := indexOf(upstreamIDs[j]); k >= 0 {
					at = k
					break
				}
			}
		}
		order = slices.Insert(order, at, id)
	}
	current := make(map[uint]int, len(all))
	for _, n := range all {
		current[n.ID] = n.SortOrder
	}
	for i, id := range order {
		if current[id] == i+1 {
			continue
		}
		if err := tx.Model(&model.Node{}).Where("id = ?", id).Update("sort_order", i+1).Error; err != nil {
			return err
		}
	}
	return nil
}

// SyncExternalSource 按来源订阅 URL 一次同步该订阅的全部节点；
// 该来源下没有节点时返回 ErrNodeNotFound，避免误把新地址当同步导入
func (s *NodeService) SyncExternalSource(source string) (*ImportResult, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, ErrExternalURLInvalid
	}
	var count int64
	if err := s.db.Model(&model.Node{}).
		Where("kind = ? AND source = ?", model.NodeExternal, source).
		Count(&count).Error; err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, ErrNodeNotFound
	}
	return s.ImportExternal(ExternalSubInput{URL: source})
}

// DeleteExternalSource 删除某来源订阅的全部节点并清理分组关系，返回删除数量；
// 该来源下没有节点时返回 ErrNodeNotFound
func (s *NodeService) DeleteExternalSource(source string) (int, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return 0, ErrExternalURLInvalid
	}
	removed := 0
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var ids []uint
		if err := tx.Model(&model.Node{}).
			Where("kind = ? AND source = ?", model.NodeExternal, source).
			Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrNodeNotFound
		}
		for _, id := range ids {
			if err := deleteNodeRows(tx, id); err != nil {
				return err
			}
			removed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// SyncExternalByNode 按某个外部节点的来源订阅重新同步
func (s *NodeService) SyncExternalByNode(id uint) (*ImportResult, error) {
	var node model.Node
	err := s.db.First(&node, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, err
	}
	if node.Kind != model.NodeExternal || node.Source == "" {
		return nil, ErrNodeInvalid
	}
	return s.ImportExternal(ExternalSubInput{URL: node.Source})
}

func checkGroupsExist(tx *gorm.DB, groupIDs []uint) error {
	if len(groupIDs) == 0 {
		return nil
	}
	var count int64
	if err := tx.Model(&model.NodeGroup{}).Where("id IN ?", groupIDs).Count(&count).Error; err != nil {
		return err
	}
	if count != int64(len(groupIDs)) {
		return ErrNodeGroupMissing
	}
	return nil
}

func allNodeNames(tx *gorm.DB) (map[string]bool, error) {
	var names []string
	if err := tx.Model(&model.Node{}).Pluck("name", &names).Error; err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set, nil
}

// uniqueNodeName 生成不冲突的节点名并登记到 names；空名按协议兜底
func uniqueNodeName(names map[string]bool, want string, protocol proxy.Protocol) string {
	base := strings.TrimSpace(want)
	if base == "" {
		base = strings.ToUpper(string(protocol)) + " 节点"
	}
	name := strings.TrimSpace(truncateRunes(base, nodeFieldMaxLen))
	for i := 2; names[name]; i++ {
		suffix := " " + strconv.Itoa(i)
		name = truncateRunes(base, nodeFieldMaxLen-utf8.RuneCountInString(suffix)) + suffix
	}
	names[name] = true
	return name
}

// deleteNodeRows 删除节点及其分组关系、入站、流量批次（事务内调用）
func deleteNodeRows(tx *gorm.DB, id uint) error {
	if err := tx.Delete(&model.Node{}, id).Error; err != nil {
		return err
	}
	if err := tx.Where(&model.NodeGroupMember{NodeID: id}).Delete(&model.NodeGroupMember{}).Error; err != nil {
		return err
	}
	if err := tx.Where(&model.CoreBatch{NodeID: id}).Delete(&model.CoreBatch{}).Error; err != nil {
		return err
	}
	return tx.Where(&model.Inbound{NodeID: id}).Delete(&model.Inbound{}).Error
}

// parseSubscriptionBody 解析外部订阅内容：Clash YAML、明文链接列表、base64 链接列表。
// 不支持的协议（如 anytls://）和解析失败的链接都计入跳过明细，不再静默丢弃
func parseSubscriptionBody(body []byte) ([]*parsedLink, []SkippedDetail, error) {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return nil, nil, ErrExternalEmpty
	}
	if strings.Contains(text, "proxies:") {
		if parsed, details, err := parseClashProxies(text); err == nil && len(parsed) > 0 {
			return parsed, details, nil
		}
	}
	lines := linkLines(text)
	if len(lines) == 0 {
		if decoded, err := decodeBase64Loose(text); err == nil {
			lines = linkLines(string(decoded))
		}
	}
	var parsed []*parsedLink
	var details []SkippedDetail
	for _, line := range lines {
		p, err := parseShareLink(line)
		if err != nil {
			details = append(details, skipDetailForLink(line))
			continue
		}
		parsed = append(parsed, p)
	}
	if len(parsed) == 0 {
		return nil, details, ErrExternalEmpty
	}
	return parsed, details, nil
}

// linkLines 取出所有形如 scheme:// 的行（含不支持的协议，跳过时要报明细）
func linkLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		scheme, _, ok := strings.Cut(line, "://")
		if !ok || scheme == "" || strings.ContainsAny(scheme, " \t") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// clashProxy 只取转换需要的字段
type clashProxy struct {
	Name           string   `yaml:"name"`
	Type           string   `yaml:"type"`
	Server         string   `yaml:"server"`
	Port           int      `yaml:"port"`
	UUID           string   `yaml:"uuid"`
	Password       string   `yaml:"password"`
	Cipher         string   `yaml:"cipher"`
	AlterID        int      `yaml:"alterId"`
	Flow           string   `yaml:"flow"`
	Network        string   `yaml:"network"`
	TLS            bool     `yaml:"tls"`
	ServerName     string   `yaml:"servername"`
	SNI            string   `yaml:"sni"`
	ALPN           []string `yaml:"alpn"`
	Fingerprint    string   `yaml:"client-fingerprint"`
	SkipCertVerify bool     `yaml:"skip-cert-verify"`
	WSOpts         *struct {
		Path             string            `yaml:"path"`
		Headers          map[string]string `yaml:"headers"`
		V2rayHTTPUpgrade bool              `yaml:"v2ray-http-upgrade"`
	} `yaml:"ws-opts"`
	GRPCOpts *struct {
		ServiceName string `yaml:"grpc-service-name"`
	} `yaml:"grpc-opts"`
	XHTTPOpts *struct {
		Path string `yaml:"path"`
		Host string `yaml:"host"`
		Mode string `yaml:"mode"`
	} `yaml:"xhttp-opts"`
	RealityOpts *struct {
		PublicKey string `yaml:"public-key"`
		ShortID   string `yaml:"short-id"`
	} `yaml:"reality-opts"`
	Plugin string `yaml:"plugin"`
	// Hysteria2 字段；ports/up/down 在 YAML 里可能是数字或字符串，用 any 接收
	Obfs         string `yaml:"obfs"`
	ObfsPassword string `yaml:"obfs-password"`
	Ports        any    `yaml:"ports"`
	Up           any    `yaml:"up"`
	Down         any    `yaml:"down"`
	HopInterval  any    `yaml:"hop-interval"`
	CertPrint    string `yaml:"fingerprint"`
	// TUIC 字段
	CongestionController string `yaml:"congestion-controller"`
	UDPRelayMode         string `yaml:"udp-relay-mode"`
	DisableSNI           bool   `yaml:"disable-sni"`
	ReduceRTT            bool   `yaml:"reduce-rtt"`
	HeartbeatInterval    any    `yaml:"heartbeat-interval"`
}

func parseClashProxies(text string) ([]*parsedLink, []SkippedDetail, error) {
	var cfg struct {
		Proxies []clashProxy `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(text), &cfg); err != nil {
		return nil, nil, err
	}
	var parsed []*parsedLink
	var details []SkippedDetail
	for _, cp := range cfg.Proxies {
		p, err := clashProxyToParsed(cp)
		if err != nil {
			reason := "parse_failed"
			if !supportedClashType(cp.Type) {
				reason = "unsupported_protocol"
			}
			details = append(details, SkippedDetail{Name: cp.Name, Protocol: strings.ToLower(cp.Type), Reason: reason})
			continue
		}
		parsed = append(parsed, p)
	}
	return parsed, details, nil
}

func supportedClashType(t string) bool {
	switch strings.ToLower(t) {
	case "vless", "vmess", "trojan", "ss", "shadowsocks", "hysteria2", "hy2", "tuic":
		return true
	}
	return false
}

func clashProxyToParsed(cp clashProxy) (*parsedLink, error) {
	if cp.Server == "" || cp.Port <= 0 || cp.Port > 65535 {
		return nil, ErrLinkInvalid
	}
	e := &endpoint{Address: cp.Server, Name: cp.Name, insecure: cp.SkipCertVerify, fingerprt: cp.Fingerprint}
	e.Port = uint16(cp.Port)
	if strings.EqualFold(cp.Type, "hysteria2") || strings.EqualFold(cp.Type, "hy2") {
		if cp.Password == "" {
			return nil, ErrLinkInvalid
		}
		e.Protocol, e.UUID = proxy.Hysteria2, cp.Password
		e.Transport = proxy.Transport{Type: proxy.TCP}
		sni := cp.SNI
		if sni == "" {
			sni = cp.ServerName
		}
		if sni == "" {
			sni = cp.Server
		}
		e.Security = proxy.Security{Type: proxy.SecurityTLS, TLS: &proxy.TLS{ServerName: sni, ALPN: cp.ALPN}}
		e.hy2 = hysteria2Settings{
			obfs:         cp.Obfs,
			obfsPassword: cp.ObfsPassword,
			ports:        yamlScalarString(cp.Ports),
			pinSHA256:    cp.CertPrint,
			upMbps:       parseMbps(yamlScalarString(cp.Up)),
			downMbps:     parseMbps(yamlScalarString(cp.Down)),
			hopInterval:  yamlScalarString(cp.HopInterval),
		}
		// 用生成的分享链接作为存储形式，四种订阅格式都能再解析输出
		link := e.link()
		if link == "" {
			return nil, ErrLinkInvalid
		}
		reparsed, err := parseShareLink(link)
		if err != nil {
			return nil, err
		}
		reparsed.Name = cp.Name
		return reparsed, nil
	}
	if strings.EqualFold(cp.Type, "tuic") {
		if cp.UUID == "" {
			return nil, ErrLinkInvalid
		}
		e.Protocol, e.UUID = proxy.TUIC, cp.UUID
		e.Transport = proxy.Transport{Type: proxy.TCP}
		sni := cp.SNI
		if sni == "" {
			sni = cp.ServerName
		}
		if sni == "" {
			sni = cp.Server
		}
		alpn := cp.ALPN
		if len(alpn) == 0 {
			alpn = []string{"h3"}
		}
		e.Security = proxy.Security{Type: proxy.SecurityTLS, TLS: &proxy.TLS{ServerName: sni, ALPN: alpn}}
		e.tuic = tuicSettings{
			password:          cp.Password,
			congestionControl: cp.CongestionController,
			udpRelayMode:      cp.UDPRelayMode,
			disableSNI:        cp.DisableSNI,
			zeroRTT:           cp.ReduceRTT,
			heartbeat:         yamlScalarString(cp.HeartbeatInterval),
		}
		link := e.link()
		if link == "" {
			return nil, ErrLinkInvalid
		}
		reparsed, err := parseShareLink(link)
		if err != nil {
			return nil, err
		}
		reparsed.Name = cp.Name
		return reparsed, nil
	}
	switch strings.ToLower(cp.Type) {
	case "vless":
		e.Protocol, e.UUID, e.flow = proxy.VLESS, cp.UUID, cp.Flow
	case "vmess":
		e.Protocol, e.UUID, e.alterID, e.vmessCipher = proxy.VMess, cp.UUID, cp.AlterID, cp.Cipher
	case "trojan":
		e.Protocol, e.UUID = proxy.Trojan, cp.Password
	case "ss", "shadowsocks":
		e.Protocol, e.UUID, e.ssPass = proxy.Shadowsocks, cp.Password, cp.Password
		e.ss = proxy.ShadowsocksSettings{Method: cp.Cipher}
		if cp.Plugin != "" {
			e.noConvert = true
		}
	default:
		return nil, ErrLinkInvalid
	}
	if e.UUID == "" || e.Protocol == proxy.Shadowsocks && cp.Cipher == "" {
		return nil, ErrLinkInvalid
	}
	q := url.Values{}
	network := strings.ToLower(cp.Network)
	if network == "" {
		network = "tcp"
	}
	if cp.WSOpts != nil && cp.WSOpts.V2rayHTTPUpgrade {
		network = "httpupgrade"
	}
	q.Set("type", network)
	if cp.WSOpts != nil {
		q.Set("path", cp.WSOpts.Path)
		q.Set("host", cp.WSOpts.Headers["Host"])
	}
	if cp.GRPCOpts != nil {
		q.Set("serviceName", cp.GRPCOpts.ServiceName)
	}
	if cp.XHTTPOpts != nil {
		q.Set("path", cp.XHTTPOpts.Path)
		q.Set("host", cp.XHTTPOpts.Host)
		q.Set("mode", cp.XHTTPOpts.Mode)
	}
	sni := cp.ServerName
	if sni == "" {
		sni = cp.SNI
	}
	switch {
	case cp.RealityOpts != nil:
		q.Set("security", "reality")
		q.Set("sni", sni)
		q.Set("pbk", cp.RealityOpts.PublicKey)
		q.Set("sid", cp.RealityOpts.ShortID)
	case cp.TLS || e.Protocol == proxy.Trojan:
		q.Set("security", "tls")
		q.Set("sni", sni)
		q.Set("alpn", strings.Join(cp.ALPN, ","))
		if cp.SkipCertVerify {
			q.Set("allowInsecure", "1")
		}
	default:
		q.Set("security", "none")
	}
	q.Set("fp", cp.Fingerprint)
	streamFromQuery(q, e)
	// 用生成的分享链接作为存储形式，四种订阅格式都能再解析输出
	link := e.link()
	if link == "" {
		return nil, ErrLinkInvalid
	}
	reparsed, err := parseShareLink(link)
	if err != nil {
		return nil, err
	}
	reparsed.Name = cp.Name
	return reparsed, nil
}

// yamlScalarString 把 YAML 标量（字符串/整数）转成字符串，其他类型返回空
func yamlScalarString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.Itoa(int(x))
	}
	return ""
}

// validateExternalURL 只做形式校验；解析结果是否内网在拨号时检查（防 DNS 重绑定）
func validateExternalURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ErrExternalURLInvalid
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ErrExternalURLInvalid
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !isPublicIP(ip) {
		return ErrExternalURLInvalid
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// fetchExternalSSRF 拉取订阅：拨号前解析并拒绝内网/回环/链路本地地址，
// 重定向逐跳重新校验，限制超时与响应大小
func fetchExternalSSRF(raw string) ([]byte, *SubUserinfo, error) {
	transport := &http.Transport{
		DialContext:           safeDialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   externalTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("重定向次数过多")
			}
			return validateExternalURL(req.URL.String())
		},
	}
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, nil, ErrExternalURLInvalid
	}
	req.Header.Set("User-Agent", "clash.meta")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%w：%v", ErrExternalFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%w：上游返回 %d", ErrExternalFetch, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxExternalBody+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w：%v", ErrExternalFetch, err)
	}
	if len(body) > maxExternalBody {
		return nil, nil, fmt.Errorf("%w：响应超过 %d MiB", ErrExternalFetch, maxExternalBody>>20)
	}
	return body, parseSubUserinfo(resp.Header.Get("Subscription-Userinfo")), nil
}

// safeDialContext 解析域名并只拨号公网 IP，避免校验后 DNS 被换成内网地址
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ip := range ips {
		if !isPublicIP(ip) {
			lastErr = ErrExternalURLInvalid
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = ErrExternalURLInvalid
	}
	return nil, lastErr
}
