package router

import (
	"bytes"
	"encoding/base64"
	"mime"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type subResp struct {
	Token   string `json:"token"`
	SubPath string `json:"sub_path"`
}

func TestSubscription(t *testing.T) {
	var logs bytes.Buffer
	old := gin.DefaultWriter
	gin.DefaultWriter = &logs
	t.Cleanup(func() { gin.DefaultWriter = old })

	r, password := newTestRouter(t)
	h := login(t, r, password)
	post := func(path, body string) uint {
		t.Helper()
		w := do(r, "POST", path, body, h)
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", path, w.Code, w.Body)
		}
		return decode[struct {
			ID uint `json:"id"`
		}](t, w.Body.Bytes()).ID
	}
	group := post("/api/groups", `{"name":"g"}`)
	limited := post("/api/plans", `{"name":"限量","group_ids":[`+itoa(group)+`],"traffic_limit":1000}`)
	unlimited := post("/api/plans", `{"name":"不限","group_ids":[`+itoa(group)+`]}`)
	post("/api/nodes", `{"name":"n","address":"x","group_ids":[`+itoa(group)+`],"inbounds":[`+inboundBody("8443", true)+`]}`)
	a := post("/api/users", `{"username":"a","role":"user","enabled":true,"plan_id":`+itoa(limited)+`,"expire_at":"2100-01-01T00:00:00Z"}`)
	b := post("/api/users", `{"username":"b","role":"user","enabled":true,"plan_id":`+itoa(unlimited)+`}`)

	if w := do(r, "GET", "/api/users/"+itoa(a)+"/subscription", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录: 期望 401，得到 %d", w.Code)
	}
	if w := do(r, "GET", "/api/users/999/subscription", "", h); w.Code != http.StatusNotFound {
		t.Fatalf("用户不存在: 期望 404，得到 %d", w.Code)
	}
	get := func(id uint) subResp {
		t.Helper()
		return decode[subResp](t, do(r, "GET", "/api/users/"+itoa(id)+"/subscription", "", h).Body.Bytes())
	}
	sub := get(a)
	if sub.Token == "" {
		t.Fatalf("订阅: %+v", sub)
	}

	path := "/api/sub/" + sub.Token
	for ua, contentType := range map[string]string{
		"v2rayN/7.0":            "text/plain; charset=utf-8",
		"":                      "text/plain; charset=utf-8",
		"clash-verge/v2.4.0":    "text/yaml; charset=utf-8",
		"mihomo/1.19":           "text/yaml; charset=utf-8",
		"Stash/3.6.0 Clash/1.9": "text/yaml; charset=utf-8",
		"SFA (sing-box 1.14.0)": "application/json; charset=utf-8",
		"HiddifyNext/4.0 (android) like ClashMeta v2ray sing-box": "application/json; charset=utf-8",
	} {
		w := do(r, "GET", path, "", map[string]string{"User-Agent": ua})
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != contentType {
			t.Errorf("%q: %d %s，期望 %s", ua, w.Code, w.Header().Get("Content-Type"), contentType)
		}
	}
	w := do(r, "GET", path+"?format=links", "", map[string]string{"User-Agent": "clash"})
	if body, err := base64.StdEncoding.DecodeString(w.Body.String()); err != nil || !strings.HasPrefix(string(body), "vless://") {
		t.Fatalf("format 参数应优先于 User-Agent: %v %s", err, w.Body)
	}
	if got := w.Header().Get("Subscription-Userinfo"); got != "upload=0; download=0; total=1000; expire=4102444800" {
		t.Errorf("流量和到期时间: %s", got)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("订阅不应被缓存")
	}
	w = do(r, "GET", "/api/sub/"+get(b).Token, "", nil)
	if got := w.Header().Get("Subscription-Userinfo"); got != "upload=0; download=0" {
		t.Errorf("不限流量和时间: %s", got)
	}

	checkName := func(format, title, name string) {
		t.Helper()
		w := do(r, "GET", path+"?format="+format, "", nil)
		disposition := w.Header().Get("Content-Disposition")
		media, params, err := mime.ParseMediaType(disposition)
		if w.Code != 200 || w.Header().Get("Profile-Title") != title || err != nil || media != "attachment" || params["filename"] != name {
			t.Fatalf("%s 期望 %q、%q，得到 %d %v", format, title, name, w.Code, w.Header())
		}
		if strings.HasPrefix(title, "base64:") && !strings.Contains(disposition, `filename="x-ui"; filename*=`) {
			t.Errorf("缺少兼容文件名: %s", disposition)
		}
	}
	put := func(url, body string) {
		t.Helper()
		if w := do(r, "PUT", url, body, h); w.Code != 200 {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body)
		}
	}
	checkName("links", "x-ui", "x-ui")
	put("/api/settings", `{"timezone":"UTC","subscription_name":"My Nodes"}`)
	put("/api/subscription-templates/clash", `{"content":"mode: rule","subscription_name":"我的节点"}`)
	put("/api/subscription-templates/clash", `{"content":""}`)
	checkName("clash", "base64:"+base64.StdEncoding.EncodeToString([]byte("我的节点")), "我的节点")
	checkName("stash", "My Nodes", "My Nodes")
	checkName("sing-box", "My Nodes", "My Nodes")
	checkName("links", "My Nodes", "My Nodes")
	planURL := "/api/plans/" + itoa(limited)
	plan := `{"name":"限量","group_ids":[` + itoa(group) + `],"traffic_limit":1000,"subscription_name":`
	put(planURL, plan+`"VIP\"1"}`)
	checkName("clash", `VIP"1`, `VIP"1`)
	checkName("links", `VIP"1`, `VIP"1`)
	put(planURL, plan+`""}`)
	put("/api/subscription-templates/clash", `{"content":"","subscription_name":""}`)
	checkName("clash", "My Nodes", "My Nodes")
	resetTemplate := do(r, "PUT", "/api/subscription-templates/clash", `{"content":""}`, h)
	if decode[map[string]any](t, resetTemplate.Body.Bytes())["subscription_name"] != "" {
		t.Error("模板名称不应回填全局值")
	}

	if w := do(r, "GET", path+"?format=nope", "", nil); w.Code != http.StatusBadRequest {
		t.Errorf("未知格式: 期望 400，得到 %d", w.Code)
	}
	if w := do(r, "GET", "/api/sub/nope", "", nil); w.Code != http.StatusNotFound || !strings.HasPrefix(w.Body.String(), `{"msg":`) {
		t.Errorf("无效令牌: %d %s", w.Code, w.Body)
	}
	do(r, "POST", path, "", nil)
	do(r, "GET", path+"/extra", "", nil)

	reset := decode[subResp](t, do(r, "POST", "/api/users/"+itoa(a)+"/subscription/reset", "", h).Body.Bytes())
	if reset.Token == "" || reset.Token == sub.Token {
		t.Fatalf("重置后令牌应变化: %+v", reset)
	}
	if w := do(r, "GET", path, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("旧地址: 期望 404，得到 %d", w.Code)
	}
	if !strings.Contains(logs.String(), "/api/users") || strings.Contains(logs.String(), sub.Token) {
		t.Fatalf("访问日志不应含订阅令牌: %s", logs.String())
	}
}

func TestSubPath(t *testing.T) {
	r, password := newTestRouter(t)
	h := login(t, r, password)
	post := func(path, body string) uint {
		t.Helper()
		w := do(r, "POST", path, body, h)
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", path, w.Code, w.Body)
		}
		return decode[struct {
			ID uint `json:"id"`
		}](t, w.Body.Bytes()).ID
	}
	group := post("/api/groups", `{"name":"g"}`)
	plan := post("/api/plans", `{"name":"p","group_ids":[`+itoa(group)+`]}`)
	post("/api/nodes", `{"name":"n","address":"x","group_ids":[`+itoa(group)+`],"inbounds":[`+inboundBody("8443", true)+`]}`)
	user := post("/api/users", `{"username":"a","role":"user","enabled":true,"plan_id":`+itoa(plan)+`}`)
	sub := decode[subResp](t, do(r, "GET", "/api/users/"+itoa(user)+"/subscription", "", h).Body.Bytes())
	if sub.SubPath != "api/sub" {
		t.Fatalf("默认前缀: %+v", sub)
	}
	if w := do(r, "GET", "/api/sub/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("默认前缀拉订阅: %d", w.Code)
	}

	putSettings := func(subPath string) int {
		t.Helper()
		return do(r, "PUT", "/api/settings", `{"timezone":"UTC","sub_path":"`+subPath+`"}`, h).Code
	}
	for _, bad := range []string{"", "/my", "my/", "my//sub", "../x", "my sub", "my.sub", "中文", "api", "api/users", "api/server", "assets/x", "settings/x", "login", "a/b/c/d/e", strings.Repeat("a", 33), strings.Repeat("a/", 32) + "a"} {
		if code := putSettings(bad); code != http.StatusBadRequest {
			t.Errorf("非法前缀 %q: 期望 400，得到 %d", bad, code)
		}
	}
	if w := do(r, "GET", "/api/sub/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("非法修改后旧前缀应不变: %d", w.Code)
	}

	if code := putSettings("my/sub"); code != http.StatusOK {
		t.Fatalf("改前缀: %d", code)
	}
	if w := do(r, "GET", "/my/sub/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("新前缀拉订阅: %d %s", w.Code, w.Body)
	}
	if w := do(r, "GET", "/api/sub/"+sub.Token, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("旧前缀: 期望 404，得到 %d", w.Code)
	}
	if w := do(r, "GET", "/my/sub/nope", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("新前缀无效令牌: 期望 404，得到 %d", w.Code)
	}
	sub = decode[subResp](t, do(r, "GET", "/api/users/"+itoa(user)+"/subscription", "", h).Body.Bytes())
	if sub.SubPath != "my/sub" {
		t.Fatalf("订阅接口应返回新前缀: %+v", sub)
	}
	settings := decode[map[string]any](t, do(r, "GET", "/api/settings", "", h).Body.Bytes())
	if settings["sub_path"] != "my/sub" {
		t.Fatalf("设置应返回新前缀: %v", settings)
	}
	// 不带 sub_path 保存其他设置不应改掉前缀
	if w := do(r, "PUT", "/api/settings", `{"timezone":"UTC"}`, h); w.Code != http.StatusOK {
		t.Fatalf("保存其他设置: %d", w.Code)
	}
	if w := do(r, "GET", "/my/sub/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("保存其他设置后前缀应不变: %d", w.Code)
	}
	// 单段前缀也可以
	if code := putSettings("ceshi"); code != http.StatusOK {
		t.Fatalf("单段前缀: %d", code)
	}
	if w := do(r, "GET", "/ceshi/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("单段前缀拉订阅: %d", w.Code)
	}
	if w := do(r, "GET", "/my/sub/"+sub.Token, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("再改后旧前缀: 期望 404，得到 %d", w.Code)
	}
	// 前端设置页的完整保存 payload（含时区/证书/订阅名称）改前缀也不能变回去
	w := do(r, "PUT", "/api/settings", `{"timezone":"Asia/Shanghai","certificate_id":0,"subscription_name":"","sub_path":"turison"}`, h)
	if w.Code != http.StatusOK || decode[map[string]any](t, w.Body.Bytes())["sub_path"] != "turison" {
		t.Fatalf("完整 payload 改前缀: %d %s", w.Code, w.Body)
	}
	sub = decode[subResp](t, do(r, "GET", "/api/users/"+itoa(user)+"/subscription", "", h).Body.Bytes())
	if sub.SubPath != "turison" {
		t.Fatalf("订阅接口应返回 turison: %+v", sub)
	}
	if w := do(r, "GET", "/turison/"+sub.Token, "", nil); w.Code != http.StatusOK {
		t.Fatalf("turison 前缀拉订阅: %d", w.Code)
	}
	if w := do(r, "GET", "/api/sub/"+sub.Token, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("改 turison 后旧前缀: 期望 404，得到 %d", w.Code)
	}
}
