package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fetchMediaURL 本体：下载内容、mime、文件名（allowPrivate 只在测试里开）。
func TestFetchMediaURL(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png-data"))
	}))
	defer ts.Close()

	data, mimeType, filename, err := fetchMediaURL(context.Background(), ts.URL+"/pic.png", true)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "png-data" || mimeType != "image/png" || filename != "pic.png" {
		t.Fatalf("结果不对: %q %q %q", data, mimeType, filename)
	}
	// 不开 allowPrivate 时本机地址必须被拒。
	if _, _, _, err := fetchMediaURL(context.Background(), ts.URL+"/pic.png", false); err == nil {
		t.Fatal("私网地址应被拒绝")
	}
}
