package service

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

var (
	ErrSubscriptionNotFound    = errors.New("订阅不存在")
	ErrSubscriptionUnavailable = errors.New("订阅暂时不可用")
	ErrSubTokenInvalid         = errors.New("订阅地址只能包含字母、数字、连字符和下划线，长度 4～64 个字符")
	ErrSubTokenExists          = errors.New("该订阅地址已被其他用户使用")
)

// SubscriptionFormat 是订阅内容的格式，对应不同的客户端
type SubscriptionFormat string

const (
	// FormatLinks 是逐行排列的分享链接整体做 base64
	FormatLinks   SubscriptionFormat = "links"
	FormatClash   SubscriptionFormat = "clash"
	FormatStash   SubscriptionFormat = "stash"
	FormatSingBox SubscriptionFormat = "sing-box"
)

func (f SubscriptionFormat) Valid() bool {
	switch f {
	case FormatLinks, FormatClash, FormatStash, FormatSingBox:
		return true
	default:
		return false
	}
}

// SubscriptionService 管理订阅令牌，并把用户可用的入站生成各客户端的订阅内容
type SubscriptionService struct {
	db    *gorm.DB
	users *UserService
}

func NewSubscriptionService(db *gorm.DB, users *UserService) *SubscriptionService {
	return &SubscriptionService{db: db, users: users}
}

// Token 返回用户的订阅令牌，不检查用户状态
func (s *SubscriptionService) Token(userID uint) (string, error) {
	var user model.User
	err := s.db.Select("sub_token").First(&user, userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", ErrUserNotFound
	}
	return user.SubToken, err
}

// SetToken 自定义订阅令牌，旧地址立即失效；UUID 不变
func (s *SubscriptionService) SetToken(userID uint, token string) (string, error) {
	token = strings.TrimSpace(token)
	if len(token) < 4 || len(token) > 64 {
		return "", ErrSubTokenInvalid
	}
	for _, r := range token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return "", ErrSubTokenInvalid
		}
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.User{}).Where("sub_token = ? AND id <> ?", token, userID).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrSubTokenExists
		}
		res := tx.Model(&model.User{ID: userID}).Update("sub_token", token)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 改成与当前相同的值时 RowsAffected 也可能为 0，先确认用户存在
			var n int64
			if err := tx.Model(&model.User{}).Where("id = ?", userID).Count(&n).Error; err != nil {
				return err
			}
			if n == 0 {
				return ErrUserNotFound
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// Reset 更换订阅令牌和 UUID，返回新令牌
func (s *SubscriptionService) Reset(userID uint) (string, error) {
	r, err := s.users.ResetSubscription(userID)
	if err != nil {
		return "", err
	}
	return r.SubToken, nil
}

type SubscriptionInfo struct {
	*UserRecord
	Name string
}

// Content 按令牌生成订阅内容。用户不可用或没有可输出的入站时返回 ErrSubscriptionUnavailable，
// 不返回空内容：客户端收到错误会保留已有配置，收到空列表则可能清空节点
func (s *SubscriptionService) Content(token string, format SubscriptionFormat) ([]byte, *SubscriptionInfo, error) {
	if token == "" {
		return nil, nil, ErrSubscriptionNotFound
	}
	var user model.User
	err := s.db.Where("sub_token = ?", token).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, ErrSubscriptionNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	record, err := s.users.record(&user)
	if err != nil {
		return nil, nil, err
	}
	if record.Status != model.UserActive {
		return nil, nil, ErrSubscriptionUnavailable
	}
	all, err := s.endpoints(&user)
	if err != nil {
		return nil, nil, err
	}
	var endpoints []*endpoint
	for _, e := range all {
		if e.supports(format) {
			endpoints = append(endpoints, e)
		}
	}
	if len(endpoints) == 0 {
		return nil, nil, ErrSubscriptionUnavailable
	}
	info := &SubscriptionInfo{UserRecord: record, Name: record.Plan.SubscriptionName}
	if format == FormatLinks {
		if info.Name == "" {
			if err := s.readName(s.db, subscriptionNameKey, &info.Name); err != nil {
				return nil, nil, err
			}
		}
		links := make([]string, len(endpoints))
		for i, e := range endpoints {
			links[i] = e.link()
		}
		return []byte(base64.StdEncoding.EncodeToString([]byte(strings.Join(links, "\n")))), info, nil
	}
	t, err := newSubscriptionTemplate(format)
	if err != nil {
		return nil, nil, err
	}
	info.Name, err = t.load(s.db, info.Name)
	if err != nil {
		return nil, nil, err
	}
	body, err := t.encode(endpoints)
	return body, info, err
}

func (s *SubscriptionService) readName(db *gorm.DB, key string, name *string) error {
	return db.Model(&model.Setting{}).Where(&model.Setting{Key: key}).Pluck("value", name).Error
}

// endpoints 返回用户可用的入站，按节点手动顺序（sort_order、ID）、入站 ID 升序；
// 不含只监听本机的和证书尚未签发的
func (s *SubscriptionService) endpoints(user *model.User) ([]*endpoint, error) {
	if user.PlanID == 0 {
		return nil, nil
	}
	groups := s.db.Model(&model.PlanGroup{}).Select("group_id").Where("plan_id = ?", user.PlanID)
	members := s.db.Model(&model.NodeGroupMember{}).Select("node_id").Where("group_id IN (?)", groups)
	var nodes []model.Node
	if err := s.db.Where("id IN (?)", members).Order("sort_order").Order("id").Find(&nodes).Error; err != nil {
		return nil, err
	}
	nodeByID := make(map[uint]model.Node, len(nodes))
	nodeIDs := make([]uint, len(nodes))
	for i, n := range nodes {
		nodeByID[n.ID], nodeIDs[i] = n, n.ID
	}
	var rows []model.Inbound
	if err := s.db.Where("node_id IN ? AND enabled = ?", nodeIDs, true).Order("node_id").Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	certs, err := s.certificates(rows)
	if err != nil {
		return nil, err
	}

	var endpoints []*endpoint
	names := make(map[string]bool, len(rows))
	dedupeName := func(e *endpoint) {
		base := e.Name
		for n := 2; names[e.Name]; n++ {
			e.Name = fmt.Sprintf("%s %d", base, n)
		}
		names[e.Name] = true
	}
	// 按节点顺序输出：手动/外部节点由分享链接生成 endpoint，管理节点输出其入站
	inboundsByNode := make(map[uint][]*model.Inbound, len(nodes))
	for i := range rows {
		inboundsByNode[rows[i].NodeID] = append(inboundsByNode[rows[i].NodeID], &rows[i])
	}
	// 自动中转改写用：手动/外部节点 endpoint 及其原始地址，改写后不再参与匹配
	type manualEndpoint struct {
		e       *endpoint
		address string
		port    uint16
	}
	var manuals []manualEndpoint
	type autoRelay struct {
		row  *model.Inbound
		node model.Node
	}
	var autoRelays []autoRelay
	for _, node := range nodes {
		if !node.Managed() {
			e, err := endpointForNode(node.Name, node.Link)
			if err != nil {
				continue // 链接损坏时跳过该节点，不拖垮整份订阅
			}
			dedupeName(e)
			endpoints = append(endpoints, e)
			manuals = append(manuals, manualEndpoint{e, e.Address, e.Port})
			continue
		}
		for _, row := range inboundsByNode[node.ID] {
			r, err := newInboundRecord(row)
			if err != nil {
				return nil, err
			}
			if ip, err := netip.ParseAddr(r.Listen); err == nil && ip.Unmap().IsLoopback() {
				continue
			}
			if r.Protocol == proxy.DokodemoDoor {
				if r.RelayAuto {
					autoRelays = append(autoRelays, autoRelay{row, node})
				}
				continue // 中转入站对客户端透明，不进订阅
			}
			e, err := newEndpoint(nodeByID[r.NodeID], r, user.UUID)
			if err != nil {
				return nil, fmt.Errorf("入站 %d: %w", r.ID, err)
			}
			if t := r.Security.TLS; t != nil {
				cert, ok := certs[t.CertificateID]
				if !ok || cert.CertPEM == "" {
					continue
				}
				if e.Untrusted, err = s.untrusted(&cert, t.ServerName); err != nil {
					return nil, fmt.Errorf("证书 %d: %w", cert.ID, err)
				}
			}
			dedupeName(e)
			endpoints = append(endpoints, e)
		}
	}
	// 自动中转：与目标地址:端口一致、或已手动指向中转地址:共享端口的
	// 手动/外部节点，改指向中转节点和该用户的专属端口，流量经专属端口
	// 按用户统计；对应不上的保持原样不改写（不静默错配）
	rewritten := make(map[*endpoint]bool)
	for _, ar := range autoRelays {
		var targets []*endpoint
		for _, m := range manuals {
			if !rewritten[m.e] && relayMatch(m.address, m.port, ar.node.Address, ar.row) {
				targets = append(targets, m.e)
			}
		}
		if len(targets) == 0 {
			continue
		}
		if relayOwnTarget(s.db, ar.row) {
			// 目标是本面板管理入站：凭据换成使用者本人、走共享端口，
			// 流量只在目标入站按本人统计，避免串账和双倍计数
			for _, e := range targets {
				e.UUID = user.UUID
				rewriteEndpointHost(e, ar.node.Address, ar.row.Port)
				rewritten[e] = true
			}
			continue
		}
		ports, err := ensureRelayPorts(s.db, ar.row, []uint{user.ID})
		if err != nil {
			return nil, err
		}
		alloc := ports[user.ID]
		for _, e := range targets {
			rewriteEndpointHost(e, ar.node.Address, alloc.Port)
			rewritten[e] = true
		}
	}
	return endpoints, nil
}

// certificates 返回 rows 引用的证书，不含私钥
func (s *SubscriptionService) certificates(rows []model.Inbound) (map[uint]model.Certificate, error) {
	var ids []uint
	for _, r := range rows {
		if r.CertificateID != 0 {
			ids = append(ids, r.CertificateID)
		}
	}
	byID := make(map[uint]model.Certificate, len(ids))
	if len(ids) == 0 {
		return byID, nil
	}
	var certs []model.Certificate
	if err := s.db.Select("id", "source", "cert_pem").Where("id IN ?", ids).Find(&certs).Error; err != nil {
		return nil, err
	}
	for _, c := range certs {
		byID[c.ID] = c
	}
	return byID, nil
}

// untrusted 判断上传的证书是否由系统不认识的 CA 签发（含自签），是则返回叶子证书，否则返回 nil。
// 过期、域名不符不算，让客户端照常报错
func (s *SubscriptionService) untrusted(cert *model.Certificate, serverName string) (*x509.Certificate, error) {
	if cert.Source != string(CertUpload) {
		return nil, nil
	}
	var chain []*x509.Certificate
	for block, rest := pem.Decode([]byte(cert.CertPEM)); block != nil; block, rest = pem.Decode(rest) {
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		chain = append(chain, c)
	}
	if len(chain) == 0 {
		return nil, ErrCertificateInvalid
	}
	leaf, now := chain[0], s.users.now()
	// 先单独检查有效期和域名：系统的校验接口对多个问题并存的证书只报其中一个，各平台报的不同
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) || leaf.VerifyHostname(serverName) != nil {
		return nil, nil
	}
	opts := x509.VerifyOptions{Intermediates: x509.NewCertPool(), CurrentTime: now}
	for _, c := range chain[1:] {
		opts.Intermediates.AddCert(c)
	}
	var unknown x509.UnknownAuthorityError
	if _, err := leaf.Verify(opts); errors.As(err, &unknown) {
		return leaf, nil
	}
	return nil, nil
}
