package model

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// 节点来源：空串或 managed 为面板管理的节点（旧数据为空串），manual 为手动添加的分享链接，
// external 为外部订阅导入
const (
	NodeManaged  = "managed"
	NodeManual   = "manual"
	NodeExternal = "external"
)

type Node struct {
	ID      uint   `gorm:"primaryKey"`
	Name    string `gorm:"size:255;uniqueIndex;not null"`
	Address string `gorm:"size:255;not null"`
	Token   string `gorm:"size:64;uniqueIndex;not null"`
	Remark  string `gorm:"size:255;not null;default:''"`
	Kind    string `gorm:"size:16;not null;default:'managed'"`
	// Link 是手动/外部节点的分享链接，管理节点为空
	Link string `gorm:"type:text;not null;default:''"`
	// Protocol 是手动/外部节点的协议，管理节点由入站决定
	Protocol string `gorm:"size:32;not null;default:''"`
	// Source 是外部订阅的 URL，手动和管理节点为空
	Source string `gorm:"type:text;not null;default:''"`
	// SourceKey 标识节点在外部订阅中的身份，同步时按它增删
	SourceKey string `gorm:"size:64;not null;default:'';index"`
	// 节点应运行的 Xray 内核版本，空串表示没有指定，节点保持现有的内核
	XrayVersion string `gorm:"size:64;not null;default:''"`
	// SortOrder 是手动排序值，列表与订阅按它升序（相同按 ID）；旧数据为 0，
	// 新节点取现有最大值加一排到最后，手动排序后为从 1 开始的连续序号
	SortOrder int `gorm:"not null;default:0;index"`
	// 外部订阅的流量信息，来自源站 Subscription-Userinfo 响应头，同一来源的节点相同；
	// 字节数，SubExpire 为到期时间戳（秒），0 表示源站未提供。手动/管理节点恒为 0
	SubUpload   int64 `gorm:"not null;default:0"`
	SubDownload int64 `gorm:"not null;default:0"`
	SubTotal    int64 `gorm:"not null;default:0"`
	SubExpire   int64 `gorm:"not null;default:0"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Managed 判断是否为面板管理的节点
func (n *Node) Managed() bool { return n.Kind == "" || n.Kind == NodeManaged }

// NewToken 生成新令牌，写入 Token 并返回
func (n *Node) NewToken() string {
	n.Token = randomToken()
	return n.Token
}

// randomToken 返回 32 字节随机数的 hex
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read 不会返回错误
	return hex.EncodeToString(b)
}
