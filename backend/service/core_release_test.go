package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestCoreVersions(t *testing.T) {
	latest, list, calls := "", "", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body := list
		if r.URL.Path == "/releases/latest" {
			body = latest
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Now()
	s := NewCoreReleaseService(srv.URL+"/releases", func() time.Time { return now })
	get := func() (CoreVersions, error) { return s.Versions(context.Background()) }

	if _, err := get(); err == nil {
		t.Fatal("还没有发布过时应报错")
	}
	// 撤回到 1.0.0 后，最新版不是列表里的第一个；不合法的标签不能选
	latest, list = `{"tag_name":"1.0.0"}`, `[{"tag_name":"1.1.0"},{"tag_name":"a/b"},{"tag_name":"1.0.0"}]`
	v, err := get()
	if err != nil || v.Latest != "1.0.0" || !slices.Equal(v.Versions, []string{"1.1.0", "1.0.0"}) {
		t.Fatalf("上次失败的结果不应缓存，实际 %+v %v", v, err)
	}
	// 最新版早于最近的 30 个时也要能选
	latest = `{"tag_name":"0.9.0"}`
	n := calls
	if v, _ := get(); v.Latest != "1.0.0" || calls != n {
		t.Fatalf("缓存期内不应再请求，实际 %+v", v)
	}
	now = now.Add(coreReleaseCache)
	if v, _ := get(); v.Latest != "0.9.0" || !slices.Contains(v.Versions, "0.9.0") {
		t.Fatalf("缓存过期后应重新查询，实际 %+v", v)
	}
}

func TestPackageProxy(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/x-ui-xray/releases/download/1.1.1/x-ui-xray-linux-amd64.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("package"))
	}))
	defer srv.Close()
	s := NewCoreReleaseService(srv.URL+"/releases", time.Now)
	s.owner = srv.URL
	for range 2 {
		b, err := s.Package(context.Background(), "x-ui-xray", "1.1.1", "amd64")
		if err != nil || string(b) != "package" {
			t.Fatalf("代下载失败: %q %v", b, err)
		}
	}
	if calls != 1 {
		t.Fatalf("第二次应走缓存，实际请求 GitHub %d 次", calls)
	}
	for _, c := range [][3]string{
		{"evil", "1.1.1", "amd64"},
		{"x-ui-xray", "../1.1.1", "amd64"},
		{"x-ui-xray", "1.1.1", "arm"},
	} {
		if _, err := s.Package(context.Background(), c[0], c[1], c[2]); err != ErrPackageInvalid {
			t.Errorf("%v 应拒绝，实际 %v", c, err)
		}
	}
	if _, err := s.Package(context.Background(), "x-ui-xray", "9.9.9", "amd64"); err == nil {
		t.Error("GitHub 上没有的版本应报错")
	}
}
