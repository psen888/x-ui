package service

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

var (
	ErrInboundNotFound   = errors.New("协议不存在")
	ErrInboundPortExists = errors.New("端口已被占用")
	ErrInboundInvalid    = errors.New("备注最长 255 个字符")
)

// InboundInput 是创建和修改入站时提交的内容：代理配置加上面板自己的字段
type InboundInput struct {
	proxy.Inbound
	Remark  string `json:"remark"`
	Enabled bool   `json:"enabled"`
	// 只用于 dokodemo-door 中转：绑定的用户，0 表示不绑定不统计
	UserID uint `json:"user_id"`
	// 只用于 dokodemo-door 中转：自动为每个有权用户分配专属端口统计，与 UserID 互斥
	RelayAuto bool `json:"relay_auto"`
	// 自动分配专属端口的起始端口，0 表示自动
	RelayPortStart uint16 `json:"relay_port_start"`
}

// normalize 校验并整理输入，代理配置的错误为 *proxy.Error
func (in *InboundInput) normalize() error {
	in.Remark = strings.TrimSpace(in.Remark)
	if utf8.RuneCountInString(in.Remark) > nodeFieldMaxLen {
		return ErrInboundInvalid
	}
	if in.Protocol != proxy.DokodemoDoor {
		in.UserID, in.RelayAuto, in.RelayPortStart = 0, false, 0
	}
	if in.RelayAuto {
		in.UserID = 0 // 自动按用户统计与单用户绑定互斥
	}
	return in.Inbound.Normalize()
}

// apply 把已校验的输入写进 m，JSON 列在这里编码
func (in *InboundInput) apply(m *model.Inbound) error {
	transport, err := json.Marshal(in.Transport)
	if err != nil {
		return err
	}
	security, err := json.Marshal(in.Security)
	if err != nil {
		return err
	}
	m.Port, m.Listen, m.Remark, m.Enabled = in.Port, in.Listen, in.Remark, in.Enabled
	m.UserID, m.RelayAuto, m.RelayPortStart = in.UserID, in.RelayAuto, in.RelayPortStart
	m.Protocol, m.Core = string(in.Protocol), string(in.Core)
	m.Transport, m.Security, m.Settings = string(transport), string(security), string(in.Settings)
	m.CertificateID = 0
	if in.Security.TLS != nil {
		m.CertificateID = in.Security.TLS.CertificateID
	}
	return nil
}

// insert 在 nodeID 节点上创建已校验的入站，调用方负责确认节点存在
func (in *InboundInput) insert(tx *gorm.DB, nodeID uint) (*model.Inbound, error) {
	if err := in.checkPortFree(tx, nodeID, 0); err != nil {
		return nil, err
	}
	if err := in.checkCertificate(tx); err != nil {
		return nil, err
	}
	if err := in.checkUser(tx); err != nil {
		return nil, err
	}
	row := model.Inbound{NodeID: nodeID}
	if err := in.apply(&row); err != nil {
		return nil, err
	}
	if err := tx.Create(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// checkCertificate 检查 TLS 引用的证书存在且覆盖 server_name，错误为 *proxy.Error
func (in *InboundInput) checkCertificate(tx *gorm.DB) error {
	tls := in.Security.TLS
	if tls == nil {
		return nil
	}
	var cert model.Certificate
	err := tx.Select("id", "domains").First(&cert, tls.CertificateID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &proxy.Error{Field: "security.tls.certificate_id", Msg: "证书不存在"}
	}
	if err != nil {
		return err
	}
	domains, err := decodeDomains(cert.Domains)
	if err != nil {
		return err
	}
	if !domains.Covers(tls.ServerName) {
		return &proxy.Error{Field: "security.tls.server_name", Msg: "域名不在证书范围内"}
	}
	return nil
}

// checkUser 检查中转绑定的用户存在；只能绑一个，中转没有认证无法区分连接属于谁
func (in *InboundInput) checkUser(tx *gorm.DB) error {
	if in.UserID == 0 {
		return nil
	}
	var count int64
	if err := tx.Model(&model.User{}).Where("id = ?", in.UserID).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return &proxy.Error{Field: "user_id", Msg: "绑定的用户不存在"}
	}
	return nil
}

// InboundRecord 是解码后的入站
type InboundRecord struct {
	ID      uint
	NodeID  uint
	Remark  string
	Enabled bool
	// 中转绑定的用户，0 表示未绑定
	UserID uint
	// 自动按用户分配专属端口统计，及起始端口（0 为自动）
	RelayAuto      bool
	RelayPortStart uint16
	// RelayAuto 时目标能否对应到手动/外部节点，对应不上时不分配不改写，供界面提示
	RelayMatched bool
	// RelayAuto 时已分配专属端口的汇总（数量、最小、最大），无分配或非自动中转时为 0，
	// 供界面提示用户在中转服务器安全组/防火墙放行哪段端口
	RelayPortCount int
	RelayPortMin   uint16
	RelayPortMax   uint16
	proxy.Inbound
}

func newInboundRecord(m *model.Inbound) (*InboundRecord, error) {
	r := &InboundRecord{ID: m.ID, NodeID: m.NodeID, Remark: m.Remark, Enabled: m.Enabled, UserID: m.UserID,
		RelayAuto: m.RelayAuto, RelayPortStart: m.RelayPortStart}
	r.Port, r.Listen = m.Port, m.Listen
	r.Protocol, r.Core = proxy.Protocol(m.Protocol), proxy.Core(m.Core)
	r.Settings = json.RawMessage(m.Settings)
	if err := json.Unmarshal([]byte(m.Transport), &r.Transport); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(m.Security), &r.Security); err != nil {
		return nil, err
	}
	return r, nil
}

type InboundService struct {
	db *gorm.DB
}

func NewInboundService(db *gorm.DB) *InboundService {
	return &InboundService{db: db}
}

// List 返回节点的全部入站，节点不存在时返回 ErrNodeNotFound
func (s *InboundService) List(nodeID uint) ([]InboundRecord, error) {
	if err := s.checkNode(s.db, nodeID); err != nil {
		return nil, err
	}
	var rows []model.Inbound
	if err := s.db.Where(&model.Inbound{NodeID: nodeID}).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]InboundRecord, len(rows))
	pointers := make([]*InboundRecord, len(rows))
	for i := range rows {
		r, err := newInboundRecord(&rows[i])
		if err != nil {
			return nil, err
		}
		if r.RelayAuto {
			r.RelayMatched = relayMatched(s.db, &rows[i])
		}
		records[i] = *r
		pointers[i] = &records[i]
	}
	if err := fillRelayPortSummaries(s.db, pointers); err != nil {
		return nil, err
	}
	return records, nil
}

// decorate 补上单条记录的自动中转界面字段（是否匹配目标、已分配专属端口汇总），
// 与 List 的口径一致，避免创建/修改（含切换启用）返回后界面标注丢失
func (s *InboundService) decorate(row *model.Inbound) (*InboundRecord, error) {
	r, err := newInboundRecord(row)
	if err != nil {
		return nil, err
	}
	if r.RelayAuto {
		r.RelayMatched = relayMatched(s.db, row)
		if err := fillRelayPortSummaries(s.db, []*InboundRecord{r}); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (s *InboundService) Create(nodeID uint, in InboundInput) (*InboundRecord, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	var row *model.Inbound
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.checkNode(tx, nodeID); err != nil {
			return err
		}
		var err error
		row, err = in.insert(tx, nodeID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.decorate(row)
}

// Update 整体替换入站配置，所属节点不变
func (s *InboundService) Update(id uint, in InboundInput) (*InboundRecord, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	var row model.Inbound
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&row, id).Error; err != nil {
			return err
		}
		if err := in.checkPortFree(tx, row.NodeID, id); err != nil {
			return err
		}
		if err := in.checkCertificate(tx); err != nil {
			return err
		}
		if err := in.checkUser(tx); err != nil {
			return err
		}
		if err := in.apply(&row); err != nil {
			return err
		}
		return tx.Save(&row).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrInboundNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.decorate(&row)
}

func (s *InboundService) Delete(id uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&model.Inbound{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrInboundNotFound
		}
		return tx.Where("inbound_id = ?", id).Delete(&model.RelayPort{}).Error
	})
}

func (s *InboundService) checkNode(tx *gorm.DB, nodeID uint) error {
	var node model.Node
	err := tx.First(&node, nodeID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNodeNotFound
	}
	if err != nil {
		return err
	}
	if !node.Managed() {
		return ErrNodeInvalid
	}
	return nil
}

// checkPortFree 检查端口是否被同一节点上 exceptID 以外的入站占用；唯一索引兜底并发写入
func (in *InboundInput) checkPortFree(tx *gorm.DB, nodeID uint, exceptID uint) error {
	var count int64
	err := tx.Model(&model.Inbound{}).Where("node_id = ? AND port = ? AND id <> ?", nodeID, in.Port, exceptID).Count(&count).Error
	if err != nil {
		return err
	}
	if count > 0 {
		return ErrInboundPortExists
	}
	// 自动中转已分配的专属端口也不能被普通入站占用（本入站自己的分配除外，
	// 改端口时专属端口保留不变，冲突只会发生在与自身分配重合时，同样要拦）
	if err := tx.Model(&model.RelayPort{}).Where("node_id = ? AND port = ? AND inbound_id <> ?", nodeID, in.Port, exceptID).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrInboundPortExists
	}
	return nil
}
