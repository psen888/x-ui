package service

import (
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNodeInputNormalize(t *testing.T) {
	got, err := NodeInput{Name: " 东京 ", Address: "\tx\n", Remark: " r ", GroupIDs: []uint{3, 1, 3, 2, 1}}.normalize()
	want := NodeInput{Name: "东京", Address: "x", Remark: "r", GroupIDs: []uint{1, 2, 3}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("去除首尾空白、分组去重排序: %+v %v", got, err)
	}
	if _, err := (NodeInput{Name: strings.Repeat("节", 255), Address: "x"}).normalize(); err != nil {
		t.Fatalf("255 个字符应合法: %v", err)
	}
	for name, in := range map[string]NodeInput{
		"名称为空":       {Address: "x"},
		"名称只有空白":     {Name: "  ", Address: "x"},
		"地址为空":       {Name: "x"},
		"名称 256 个字符": {Name: strings.Repeat("节", 256), Address: "x"},
		"备注 256 个字符": {Name: "x", Address: "x", Remark: strings.Repeat("a", 256)},
	} {
		if _, err := in.normalize(); !errors.Is(err, ErrNodeInvalid) {
			t.Fatalf("%s: 期望 ErrNodeInvalid，得到 %v", name, err)
		}
	}
}

func TestNodeStatusOnlineWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewNodeStatusStore()
	s.now = func() time.Time { return now }

	if _, _, ok := s.Get(1); ok {
		t.Fatal("未上报的节点不应有状态")
	}
	s.Report(1, "0.1.0", false, SystemStatus{CPU: 1})

	now = now.Add(nodeOnlineWindow)
	if _, online, _ := s.Get(1); !online {
		t.Fatal("恰好到窗口上限应仍在线")
	}
	now = now.Add(time.Second)
	if st, online, ok := s.Get(1); online || !ok || st.ServerVersion != "0.1.0" {
		t.Fatalf("超过窗口应离线但保留最后上报: online=%v ok=%v %+v", online, ok, st)
	}
	s.Delete(1)
	if _, _, ok := s.Get(1); ok {
		t.Fatal("删除后不应有状态")
	}
}

func TestNodeReorder(t *testing.T) {
	nodes, f := newExternalTestService(t)
	// n1、n2 给入站，手动节点排到最前，验证订阅按节点顺序交错输出
	f.inbound(t, 1, 10001, nil)
	f.inbound(t, 2, 10002, nil)
	if _, err := nodes.AddManual(ManualNodeInput{Links: testTrojan, GroupIDs: []uint{1}}); err != nil {
		t.Fatal(err)
	}
	list, err := nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	// 旧节点 sort_order 为 0 按 id，新手动节点排最后
	names := make([]string, len(list))
	for i, n := range list {
		names[i] = n.Name
	}
	if !slices.Equal(names, []string{"n1", "n2", "n3", "日本 Trojan"}) {
		t.Fatalf("初始顺序异常: %v", names)
	}
	manualID := list[3].ID

	if err := nodes.Reorder(nil); !errors.Is(err, ErrNodeInvalid) {
		t.Fatalf("空顺序应拒绝: %v", err)
	}
	if err := nodes.Reorder([]uint{1, 1}); !errors.Is(err, ErrNodeInvalid) {
		t.Fatalf("重复 id 应拒绝: %v", err)
	}
	if err := nodes.Reorder([]uint{1, 9999}); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("不存在的 id 应拒绝: %v", err)
	}

	if err := nodes.Reorder([]uint{manualID, 2, 1, 3}); err != nil {
		t.Fatal(err)
	}
	list, err = nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	names = names[:0]
	for _, n := range list {
		names = append(names, n.Name)
	}
	if !slices.Equal(names, []string{"日本 Trojan", "n2", "n1", "n3"}) {
		t.Fatalf("排序后列表顺序异常: %v", names)
	}
	// 订阅顺序跟随：手动节点、n2、n1（n3 不在套餐分组内）
	body, _, err := f.subs.Content(f.user.SubToken, FormatLinks)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(string(body))
	if err != nil {
		t.Fatal(err)
	}
	text := string(decoded)
	iManual, iN2, iN1 := strings.Index(text, escapeLink("日本 Trojan")), strings.Index(text, escapeLink("n2")), strings.Index(text, escapeLink("n1"))
	if iManual < 0 || iN2 < 0 || iN1 < 0 || !(iManual < iN2 && iN2 < iN1) {
		t.Fatalf("订阅顺序异常: %s", text)
	}
	// 新建管理节点排到最后
	created, err := nodes.Create(NewNodeInput{NodeInput: NodeInput{Name: "n4", Address: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	list, err = nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	if list[len(list)-1].ID != created.ID {
		t.Fatalf("新节点应排最后: %+v", list)
	}
}
