package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"x-ui/backend/model"
	"x-ui/proxy"
)

var (
	ErrNodeNotFound   = errors.New("节点不存在")
	ErrNodeNameExists = errors.New("名称已存在")
	ErrNodeInvalid    = errors.New("名称和地址不能为空，各字段最长 255 个字符，内核版本只能含字母、数字、点和连字符")
	// ErrNodeGroupMissing 表示 group_ids 里有不存在的分组，属于请求内容错误
	ErrNodeGroupMissing = errors.New("分组不存在")
)

const nodeFieldMaxLen = 255

// NodeInput 是创建和修改节点时可填写的字段
type NodeInput struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Remark  string `json:"remark"`
	// GroupIDs 是节点所属的全部分组，修改时整体替换
	GroupIDs []uint `json:"group_ids"`
	// XrayVersion 为空表示不指定
	XrayVersion string `json:"xray_version"`
}

// NewNodeInput 是创建节点时提交的内容：节点字段加上一起创建的入站
type NewNodeInput struct {
	NodeInput
	Inbounds []InboundInput `json:"inbounds"`
}

// NodeInboundError 是创建节点时第 Index 个入站（从 0 开始）的错误
type NodeInboundError struct {
	Index int
	Err   error
}

func (e *NodeInboundError) Error() string {
	return fmt.Sprintf("第 %d 个协议：%v", e.Index+1, e.Err)
}

func (e *NodeInboundError) Unwrap() error {
	return e.Err
}

// Invalid 判断是否为入站内容有误，而不是数据库等内部错误
func (e *NodeInboundError) Invalid() bool {
	var invalid *proxy.Error
	return errors.Is(e.Err, ErrInboundInvalid) || errors.Is(e.Err, ErrInboundPortExists) || errors.As(e.Err, &invalid)
}

// NodeRecord 是节点及其所属分组，GroupIDs 升序；Protocols 是已启用入站的协议，去重后按 proxy.Protocols 的顺序
type NodeRecord struct {
	model.Node
	GroupIDs  []uint
	Protocols []proxy.Protocol
}

// normalize 去掉首尾空白并校验长度，名称和地址必填；分组 ID 去重并升序
func (in NodeInput) normalize() (NodeInput, error) {
	out := NodeInput{
		Name:        strings.TrimSpace(in.Name),
		Address:     strings.TrimSpace(in.Address),
		Remark:      strings.TrimSpace(in.Remark),
		XrayVersion: strings.TrimSpace(in.XrayVersion),
	}
	out.GroupIDs = slices.Compact(slices.Sorted(slices.Values(in.GroupIDs)))
	if out.Name == "" || out.Address == "" || out.XrayVersion != "" && !proxy.ValidVersion(out.XrayVersion) {
		return out, ErrNodeInvalid
	}
	for _, s := range []string{out.Name, out.Address, out.Remark} {
		if utf8.RuneCountInString(s) > nodeFieldMaxLen {
			return out, ErrNodeInvalid
		}
	}
	return out, nil
}

type NodeService struct {
	db *gorm.DB
}

func NewNodeService(db *gorm.DB) *NodeService {
	return &NodeService{db: db}
}

func (s *NodeService) List() ([]NodeRecord, error) {
	var nodes []model.Node
	if err := s.db.Order("sort_order").Order("id").Find(&nodes).Error; err != nil {
		return nil, err
	}
	groups, err := s.groupIDs(s.db)
	if err != nil {
		return nil, err
	}
	protocols, err := s.protocols(s.db)
	if err != nil {
		return nil, err
	}
	records := make([]NodeRecord, len(nodes))
	for i, n := range nodes {
		records[i] = NodeRecord{Node: n, GroupIDs: groups[n.ID], Protocols: protocols[n.ID]}
	}
	return records, nil
}

func (s *NodeService) Get(id uint) (*NodeRecord, error) {
	var node model.Node
	err := s.db.First(&node, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, err
	}
	groups, err := s.groupIDs(s.db, id)
	if err != nil {
		return nil, err
	}
	protocols, err := s.protocols(s.db, id)
	if err != nil {
		return nil, err
	}
	return &NodeRecord{Node: node, GroupIDs: groups[id], Protocols: protocols[id]}, nil
}

// FindByToken 按令牌查找节点，令牌格式不对时不查库
func (s *NodeService) FindByToken(token string) (*model.Node, error) {
	if len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" {
		return nil, ErrNodeNotFound
	}
	var node model.Node
	err := s.db.Where(&model.Node{Token: token}).First(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, err
	}
	return &node, nil
}

// Create 创建节点和它的入站，任何一个入站失败时都不创建
func (s *NodeService) Create(in NewNodeInput) (*NodeRecord, error) {
	nodeIn, err := in.NodeInput.normalize()
	if err != nil {
		return nil, err
	}
	for i := range in.Inbounds {
		if err := in.Inbounds[i].normalize(); err != nil {
			return nil, &NodeInboundError{Index: i, Err: err}
		}
	}
	node := model.Node{Name: nodeIn.Name, Address: nodeIn.Address, Remark: nodeIn.Remark, XrayVersion: nodeIn.XrayVersion, Kind: model.NodeManaged}
	node.NewToken()
	var protocols map[uint][]proxy.Protocol
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.checkNameFree(tx, nodeIn.Name, 0); err != nil {
			return err
		}
		if node.SortOrder, err = nextSortOrder(tx); err != nil {
			return err
		}
		if err := tx.Create(&node).Error; err != nil {
			return err
		}
		if err := s.setGroups(tx, node.ID, nodeIn.GroupIDs); err != nil {
			return err
		}
		for i := range in.Inbounds {
			if _, err := in.Inbounds[i].insert(tx, node.ID); err != nil {
				return &NodeInboundError{Index: i, Err: err}
			}
		}
		protocols, err = s.protocols(tx, node.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &NodeRecord{Node: node, GroupIDs: nodeIn.GroupIDs, Protocols: protocols[node.ID]}, nil
}

func (s *NodeService) Update(id uint, in NodeInput) (*NodeRecord, error) {
	in, err := in.normalize()
	if err != nil {
		return nil, err
	}
	var node model.Node
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&node, id).Error; err != nil {
			return err
		}
		if err := s.checkNameFree(tx, in.Name, id); err != nil {
			return err
		}
		node.Name, node.Remark = in.Name, in.Remark
		if node.Managed() {
			node.Address, node.XrayVersion = in.Address, in.XrayVersion
		}
		if err := tx.Save(&node).Error; err != nil {
			return err
		}
		return s.setGroups(tx, id, in.GroupIDs)
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, err
	}
	protocols, err := s.protocols(s.db, id)
	if err != nil {
		return nil, err
	}
	return &NodeRecord{Node: node, GroupIDs: in.GroupIDs, Protocols: protocols[id]}, nil
}

// SetXrayVersion 把 ids 中各节点的内核改为同一个版本，忽略已不存在的节点
func (s *NodeService) SetXrayVersion(ids []uint, version string) error {
	if len(ids) == 0 || !proxy.ValidVersion(version) {
		return ErrNodeInvalid
	}
	return s.db.Model(&model.Node{}).Where("id IN ? AND (kind = ? OR kind = '')", ids, model.NodeManaged).Updates(model.Node{XrayVersion: version}).Error
}

// nextSortOrder 返回新节点的排序值：现有最大值加一，排在最后
func nextSortOrder(tx *gorm.DB) (int, error) {
	var max *int
	if err := tx.Model(&model.Node{}).Select("MAX(sort_order)").Scan(&max).Error; err != nil {
		return 0, err
	}
	if max == nil {
		return 1, nil
	}
	return *max + 1, nil
}

// Reorder 按 ids 的先后保存节点顺序，排序值从 1 开始连续编号；
// ids 不能为空、不能重复、必须都是已存在的节点。未包含的节点顺序不变，
// 前端拖拽时传全部节点（分组筛选时合并回全量顺序），保证顺序完整
func (s *NodeService) Reorder(ids []uint) error {
	if len(ids) == 0 || len(slices.Compact(slices.Sorted(slices.Values(ids)))) != len(ids) {
		return ErrNodeInvalid
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.Node{}).Where("id IN ?", ids).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(ids)) {
			return ErrNodeNotFound
		}
		for i, id := range ids {
			if err := tx.Model(&model.Node{}).Where("id = ?", id).Update("sort_order", i+1).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete 删除节点及其分组关系、入站、流量批次
func (s *NodeService) Delete(id uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&model.Node{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNodeNotFound
		}
		return deleteNodeRows(tx, id)
	})
}

// ResetToken 生成新令牌，旧令牌立即失效
func (s *NodeService) ResetToken(id uint) (string, error) {
	var existing model.Node
	if err := s.db.First(&existing, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrNodeNotFound
		}
		return "", err
	}
	if !existing.Managed() {
		return "", ErrNodeInvalid
	}
	node := model.Node{ID: id}
	res := s.db.Model(&node).Update("token", node.NewToken())
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 {
		return "", ErrNodeNotFound
	}
	return node.Token, nil
}

// setGroups 把节点的分组整体替换为 groupIDs（已去重），其中有不存在的分组时返回 ErrNodeGroupMissing
func (s *NodeService) setGroups(tx *gorm.DB, nodeID uint, groupIDs []uint) error {
	if len(groupIDs) > 0 {
		var count int64
		if err := tx.Model(&model.NodeGroup{}).Where("id IN ?", groupIDs).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(groupIDs)) {
			return ErrNodeGroupMissing
		}
	}
	if err := tx.Where(&model.NodeGroupMember{NodeID: nodeID}).Delete(&model.NodeGroupMember{}).Error; err != nil {
		return err
	}
	if len(groupIDs) == 0 {
		return nil
	}
	members := make([]model.NodeGroupMember, len(groupIDs))
	for i, g := range groupIDs {
		members[i] = model.NodeGroupMember{NodeID: nodeID, GroupID: g}
	}
	return tx.Create(&members).Error
}

// groupIDs 按节点归并分组 ID，每个节点的分组升序；不传 nodeIDs 时查全部节点
func (s *NodeService) groupIDs(tx *gorm.DB, nodeIDs ...uint) (map[uint][]uint, error) {
	q := tx.Model(&model.NodeGroupMember{}).Order("node_id, group_id")
	if len(nodeIDs) > 0 {
		q = q.Where("node_id IN ?", nodeIDs)
	}
	var members []model.NodeGroupMember
	if err := q.Find(&members).Error; err != nil {
		return nil, err
	}
	groups := make(map[uint][]uint)
	for _, m := range members {
		groups[m.NodeID] = append(groups[m.NodeID], m.GroupID)
	}
	return groups, nil
}

// protocols 返回各节点已启用入站的协议，nodeIDs 为空时查全部节点
func (s *NodeService) protocols(tx *gorm.DB, nodeIDs ...uint) (map[uint][]proxy.Protocol, error) {
	q := tx.Model(&model.Inbound{}).Distinct("node_id", "protocol").Where("enabled = ?", true)
	if len(nodeIDs) > 0 {
		q = q.Where("node_id IN ?", nodeIDs)
	}
	var rows []model.Inbound
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	protocols := make(map[uint][]proxy.Protocol)
	for _, r := range rows {
		protocols[r.NodeID] = append(protocols[r.NodeID], proxy.Protocol(r.Protocol))
	}
	// 手动/外部节点没有入站，协议取节点字段
	var manual []model.Node
	mq := tx.Model(&model.Node{}).Where("kind IN ? AND protocol <> ''", []string{model.NodeManual, model.NodeExternal})
	if len(nodeIDs) > 0 {
		mq = mq.Where("id IN ?", nodeIDs)
	}
	if err := mq.Find(&manual).Error; err != nil {
		return nil, err
	}
	for _, n := range manual {
		if len(protocols[n.ID]) == 0 {
			protocols[n.ID] = []proxy.Protocol{proxy.Protocol(n.Protocol)}
		}
	}
	for _, list := range protocols {
		slices.SortFunc(list, func(a, b proxy.Protocol) int {
			return slices.Index(proxy.Protocols, a) - slices.Index(proxy.Protocols, b)
		})
	}
	return protocols, nil
}

// checkNameFree 检查名称是否被 exceptID 以外的节点占用；唯一索引兜底并发创建
func (s *NodeService) checkNameFree(tx *gorm.DB, name string, exceptID uint) error {
	var count int64
	if err := tx.Model(&model.Node{}).Where(&model.Node{Name: name}).Where("id <> ?", exceptID).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrNodeNameExists
	}
	return nil
}
