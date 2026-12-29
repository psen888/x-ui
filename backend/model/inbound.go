package model

import "time"

// Inbound 是节点上的一个入站；Transport、Security、Settings 为 JSON，结构见 x-ui/proxy
type Inbound struct {
	ID     uint   `gorm:"primaryKey"`
	NodeID uint   `gorm:"not null;uniqueIndex:idx_inbound_node_port"`
	Port   uint16 `gorm:"not null;uniqueIndex:idx_inbound_node_port"`
	Listen string `gorm:"size:64;not null;default:''"`
	Remark string `gorm:"size:255;not null;default:''"`
	// 不设数据库默认值：GORM 创建时会把 false 当作零值改用默认值
	Enabled   bool   `gorm:"not null"`
	Protocol  string `gorm:"size:32;not null"`
	Core      string `gorm:"size:32;not null"`
	Transport string `gorm:"type:text;not null"`
	Security  string `gorm:"type:text;not null"`
	Settings  string `gorm:"type:text;not null"`
	// 安全层为 TLS 时引用的证书，与 Security 中的 certificate_id 一致，便于按证书查询；否则为 0
	CertificateID uint `gorm:"not null;default:0;index"`
	// 只用于 dokodemo-door 中转：绑定的用户，流量计入该用户；0 表示不绑定不统计
	UserID uint `gorm:"not null;default:0;index"`
	// 只用于 dokodemo-door 中转：自动为每个有权用户分配专属端口并按用户统计，
	// 与 UserID 单用户绑定互斥；开启后本入站的共享端口不再监听，避免绕过统计
	RelayAuto bool `gorm:"not null;default:false"`
	// 自动分配专属端口的起始端口，0 表示从入站端口的下一个开始找空闲端口
	RelayPortStart uint16 `gorm:"not null;default:0"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}
