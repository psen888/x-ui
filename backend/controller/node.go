package controller

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"x-ui/backend/service"
	"x-ui/backend/view"
	"x-ui/proxy"
)

type NodeController struct {
	nodes   *service.NodeService
	status  *service.NodeStatusStore
	cores   *service.CoreStatusStore
	version string
}

func NewNodeController(nodes *service.NodeService, status *service.NodeStatusStore, cores *service.CoreStatusStore, version string) *NodeController {
	return &NodeController{nodes: nodes, status: status, cores: cores, version: version}
}

type nodeView struct {
	ID      uint   `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Remark  string `json:"remark"`
	// Kind 为 managed/manual/external；Source 是外部订阅 URL（仅 external）
	Kind   string `json:"kind"`
	Source string `json:"source"`
	// SubUserinfo 是外部订阅源站的流量信息，源站未提供或非外部节点时为 null
	SubUserinfo *service.SubUserinfo `json:"sub_userinfo"`
	// SortOrder 是手动排序值，列表已按它排好
	SortOrder int `json:"sort_order"`
	// 指定的内核版本，正在运行的版本在 Cores 中
	XrayVersion   string                `json:"xray_version"`
	GroupIDs      []uint                `json:"group_ids"`
	Protocols     []proxy.Protocol      `json:"protocols"`
	Online        bool                  `json:"online"`
	ReportedAt    *time.Time            `json:"reported_at"`
	ServerVersion string                `json:"server_version"`
	UpdateFailed  bool                  `json:"update_failed"`
	System        *service.SystemStatus `json:"system"`
	// 只列出面板启动后同步过的内核
	Cores []coreView `json:"cores"`
}

type coreView struct {
	Core     proxy.Core           `json:"core"`
	Version  string               `json:"version"`
	Online   bool                 `json:"online"`
	SyncedAt time.Time            `json:"synced_at"`
	Errors   []proxy.InboundError `json:"errors"`
}

type nodeDetailView struct {
	nodeView
	Token string `json:"token"`
	// 安装命令使用的节点服务端版本，与面板相同
	InstallVersion string `json:"install_version"`
}

type tokenView struct {
	Token string `json:"token"`
}

// view 合并节点数据与内存中的运行状态
func (n *NodeController) view(node *service.NodeRecord) nodeView {
	kind := node.Kind
	if kind == "" {
		kind = "managed"
	}
	v := nodeView{ID: node.ID, Name: node.Name, Address: node.Address, Remark: node.Remark, Kind: kind, Source: node.Source, SortOrder: node.SortOrder, XrayVersion: node.XrayVersion, GroupIDs: node.GroupIDs, Protocols: node.Protocols}
	if v.Protocols == nil {
		v.Protocols = []proxy.Protocol{}
	}
	if v.GroupIDs == nil {
		v.GroupIDs = []uint{}
	}
	if node.Kind == "external" && (node.SubUpload != 0 || node.SubDownload != 0 || node.SubTotal != 0 || node.SubExpire != 0) {
		v.SubUserinfo = &service.SubUserinfo{Upload: node.SubUpload, Download: node.SubDownload, Total: node.SubTotal, Expire: node.SubExpire}
	}
	st, online, ok := n.status.Get(node.ID)
	if ok && node.Managed() {
		v.Online = online
		v.ReportedAt = &st.ReportedAt
		v.ServerVersion = st.ServerVersion
		v.UpdateFailed = st.UpdateFailed
		v.System = &st.System
	}
	v.Cores = []coreView{}
	for _, core := range proxy.Cores {
		if st, online, ok := n.cores.Get(node.ID, core); ok && node.Managed() {
			v.Cores = append(v.Cores, coreView{Core: core, Version: st.Version, Online: online, SyncedAt: st.SyncedAt, Errors: st.Errors})
		}
	}
	return v
}

func (n *NodeController) detail(node *service.NodeRecord) nodeDetailView {
	d := nodeDetailView{nodeView: n.view(node)}
	if node.Managed() {
		d.Token, d.InstallVersion = node.Token, n.version
	}
	return d
}

// AddManual 批量添加手动节点（分享链接）
func (n *NodeController) AddManual(c *gin.Context) {
	var in service.ManualNodeInput
	if err := c.ShouldBindJSON(&in); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrLinkInvalid.Error())
		return
	}
	result, err := n.nodes.AddManual(in)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, result)
}

// ImportExternal 导入或重新同步外部订阅
func (n *NodeController) ImportExternal(c *gin.Context) {
	var in service.ExternalSubInput
	if err := c.ShouldBindJSON(&in); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrExternalURLInvalid.Error())
		return
	}
	result, err := n.nodes.ImportExternal(in)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, result)
}

type externalSourceRequest struct {
	Source string `json:"source"`
}

// SyncExternalSource 按来源订阅 URL 一次同步该订阅的全部节点
func (n *NodeController) SyncExternalSource(c *gin.Context) {
	var req externalSourceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrExternalURLInvalid.Error())
		return
	}
	result, err := n.nodes.SyncExternalSource(req.Source)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, result)
}

// DeleteExternalSource 删除某来源订阅的全部节点
func (n *NodeController) DeleteExternalSource(c *gin.Context) {
	var req externalSourceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrExternalURLInvalid.Error())
		return
	}
	removed, err := n.nodes.DeleteExternalSource(req.Source)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, map[string]int{"removed": removed})
}

// SyncExternal 按节点的来源订阅重新同步
func (n *NodeController) SyncExternal(c *gin.Context) {
	id, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	result, err := n.nodes.SyncExternalByNode(id)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, result)
}

func (n *NodeController) List(c *gin.Context) {
	nodes, err := n.nodes.List()
	if err != nil {
		n.fail(c, err)
		return
	}
	views := make([]nodeView, len(nodes))
	for i := range nodes {
		views[i] = n.view(&nodes[i])
	}
	view.OK(c, views)
}

func (n *NodeController) Get(c *gin.Context) {
	id, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	node, err := n.nodes.Get(id)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, n.detail(node))
}

func (n *NodeController) Create(c *gin.Context) {
	var in service.NewNodeInput
	if err := c.ShouldBindJSON(&in); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrNodeInvalid.Error())
		return
	}
	node, err := n.nodes.Create(in)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, n.detail(node))
}

func (n *NodeController) Update(c *gin.Context) {
	id, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	var in service.NodeInput
	if err := c.ShouldBindJSON(&in); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrNodeInvalid.Error())
		return
	}
	node, err := n.nodes.Update(id, in)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, n.view(node))
}

type xrayVersionRequest struct {
	NodeIDs []uint `json:"node_ids"`
	Version string `json:"version"`
}

// SetXrayVersion 批量指定节点的内核版本
func (n *NodeController) SetXrayVersion(c *gin.Context) {
	var req xrayVersionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrNodeInvalid.Error())
		return
	}
	if err := n.nodes.SetXrayVersion(req.NodeIDs, req.Version); err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, nil)
}

type reorderRequest struct {
	NodeIDs []uint `json:"node_ids"`
}

// Reorder 保存节点手动顺序，node_ids 为调整后的先后顺序
func (n *NodeController) Reorder(c *gin.Context) {
	var req reorderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		view.Fail(c, http.StatusBadRequest, service.ErrNodeInvalid.Error())
		return
	}
	if err := n.nodes.Reorder(req.NodeIDs); err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, nil)
}

func (n *NodeController) Delete(c *gin.Context) {
	id, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	if err := n.nodes.Delete(id); err != nil {
		n.fail(c, err)
		return
	}
	n.status.Delete(id)
	n.cores.Delete(id)
	view.OK(c, nil)
}

func (n *NodeController) ResetToken(c *gin.Context) {
	id, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	token, err := n.nodes.ResetToken(id)
	if err != nil {
		n.fail(c, err)
		return
	}
	view.OK(c, tokenView{Token: token})
}

func (n *NodeController) fail(c *gin.Context, err error) {
	var inboundErr *service.NodeInboundError
	switch {
	// 409 表示节点名称重复，入站的端口冲突也归为 400
	case errors.As(err, &inboundErr) && inboundErr.Invalid():
		view.Fail(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrNodeNotFound):
		view.Fail(c, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrNodeNameExists):
		view.Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrNodeInvalid), errors.Is(err, service.ErrNodeGroupMissing),
		errors.Is(err, service.ErrLinkInvalid), errors.Is(err, service.ErrExternalURLInvalid),
		errors.Is(err, service.ErrExternalEmpty), errors.Is(err, service.ErrExternalTooMany):
		view.Fail(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrExternalFetch):
		view.Fail(c, http.StatusBadGateway, err.Error())
	default:
		_ = c.Error(err)
		view.Fail(c, http.StatusInternalServerError, "服务器错误")
	}
}
