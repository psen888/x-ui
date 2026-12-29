package controller

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"x-ui/backend/service"
	"x-ui/backend/view"
	"x-ui/proxy"
)

type InboundController struct {
	inbounds *service.InboundService
}

func NewInboundController(inbounds *service.InboundService) *InboundController {
	return &InboundController{inbounds: inbounds}
}

type inboundView struct {
	ID        uint            `json:"id"`
	NodeID    uint            `json:"node_id"`
	Remark    string          `json:"remark"`
	Enabled   bool            `json:"enabled"`
	Port      uint16          `json:"port"`
	Listen    string          `json:"listen"`
	Protocol  proxy.Protocol  `json:"protocol"`
	Core      proxy.Core      `json:"core"`
	Transport proxy.Transport `json:"transport"`
	Security  securityView    `json:"security"`
	Settings  json.RawMessage `json:"settings"`
	// 中转绑定的用户，0 表示未绑定
	UserID uint `json:"user_id"`
	// 自动为每个有权用户分配专属端口统计，及起始端口（0 为自动）
	RelayAuto      bool   `json:"relay_auto"`
	RelayPortStart uint16 `json:"relay_port_start"`
	// 自动中转的目标能否对应到手动/外部节点，对应不上时界面提示
	RelayMatched bool `json:"relay_matched"`
	// 自动中转已分配专属端口的汇总（数量、最小、最大），无分配或非自动中转时为 0，
	// 供界面提示安全组/防火墙要放行的范围
	RelayPortCount int    `json:"relay_port_count"`
	RelayPortMin   uint16 `json:"relay_port_min"`
	RelayPortMax   uint16 `json:"relay_port_max"`
}

// securityView 在 REALITY 配置里附带由私钥推导出的公钥，供客户端配置使用
type securityView struct {
	Type    proxy.SecurityType `json:"type"`
	TLS     *proxy.TLS         `json:"tls,omitempty"`
	Reality *realityView       `json:"reality,omitempty"`
}

type realityView struct {
	proxy.Reality
	PublicKey string `json:"public_key"`
}

func (i *InboundController) view(r *service.InboundRecord) inboundView {
	v := inboundView{
		ID: r.ID, NodeID: r.NodeID, Remark: r.Remark, Enabled: r.Enabled,
		Port: r.Port, Listen: r.Listen, Protocol: r.Protocol, Core: r.Core,
		Transport: r.Transport, Settings: r.Settings, UserID: r.UserID,
		RelayAuto: r.RelayAuto, RelayPortStart: r.RelayPortStart, RelayMatched: r.RelayMatched,
		RelayPortCount: r.RelayPortCount, RelayPortMin: r.RelayPortMin, RelayPortMax: r.RelayPortMax,
		Security: securityView{Type: r.Security.Type, TLS: r.Security.TLS},
	}
	if r.Security.Reality != nil {
		// 入库前已校验私钥，推导不会失败
		pub, _ := r.Security.Reality.PublicKey()
		v.Security.Reality = &realityView{Reality: *r.Security.Reality, PublicKey: pub}
	}
	return v
}

func (i *InboundController) List(c *gin.Context) {
	nodeID, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	records, err := i.inbounds.List(nodeID)
	if err != nil {
		i.fail(c, err)
		return
	}
	views := make([]inboundView, len(records))
	for k := range records {
		views[k] = i.view(&records[k])
	}
	view.OK(c, views)
}

func (i *InboundController) Create(c *gin.Context) {
	nodeID, ok := parseID(c, service.ErrNodeNotFound)
	if !ok {
		return
	}
	in, ok := i.bind(c)
	if !ok {
		return
	}
	record, err := i.inbounds.Create(nodeID, in)
	if err != nil {
		i.fail(c, err)
		return
	}
	view.OK(c, i.view(record))
}

func (i *InboundController) Update(c *gin.Context) {
	id, ok := parseID(c, service.ErrInboundNotFound)
	if !ok {
		return
	}
	in, ok := i.bind(c)
	if !ok {
		return
	}
	record, err := i.inbounds.Update(id, in)
	if err != nil {
		i.fail(c, err)
		return
	}
	view.OK(c, i.view(record))
}

func (i *InboundController) Delete(c *gin.Context) {
	id, ok := parseID(c, service.ErrInboundNotFound)
	if !ok {
		return
	}
	if err := i.inbounds.Delete(id); err != nil {
		i.fail(c, err)
		return
	}
	view.OK(c, nil)
}

func (i *InboundController) bind(c *gin.Context) (service.InboundInput, bool) {
	var in service.InboundInput
	if err := c.ShouldBindJSON(&in); err != nil {
		view.Fail(c, http.StatusBadRequest, "协议配置格式不正确")
		return in, false
	}
	return in, true
}

func (i *InboundController) fail(c *gin.Context, err error) {
	var invalid *proxy.Error
	switch {
	case errors.Is(err, service.ErrInboundNotFound), errors.Is(err, service.ErrNodeNotFound):
		view.Fail(c, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrInboundPortExists):
		view.Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrInboundInvalid), errors.As(err, &invalid):
		view.Fail(c, http.StatusBadRequest, err.Error())
	default:
		_ = c.Error(err)
		view.Fail(c, http.StatusInternalServerError, "服务器错误")
	}
}
