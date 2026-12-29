package model

import "time"

// RelayPort 是自动按用户统计的中转入站为某个用户分配的专属端口。
// 分配持久化，用户套餐变化、暂时不可用时保留，恢复后端口不变；
// 端口在同一节点上唯一，避免与普通入站及其他中转的专属端口冲突
type RelayPort struct {
	ID        uint   `gorm:"primaryKey"`
	NodeID    uint   `gorm:"not null;uniqueIndex:idx_relay_port_node_port"`
	InboundID uint   `gorm:"not null;uniqueIndex:idx_relay_port_inbound_user;index"`
	UserID    uint   `gorm:"not null;uniqueIndex:idx_relay_port_inbound_user;index"`
	Port      uint16 `gorm:"not null;uniqueIndex:idx_relay_port_node_port"`
	CreatedAt time.Time
	UpdatedAt time.Time
}
