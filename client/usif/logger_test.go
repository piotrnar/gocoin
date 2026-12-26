package usif

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
)

// TestCrossOrigin checks that other websites cannot make a browser change anything in our node.
func TestCrossOrigin(t *testing.T) {
	old := common.CFG.WebUI.AllowedIP
	defer func() {
		common.CFG.WebUI.AllowedIP = old
		common.Reset()
	}()
	common.CFG.WebUI.AllowedIP = "127.0.0.1"
	common.Reset()

	var called bool
	h := TrackingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	for _, x := range []struct {
		name, method, site, origin string
		ok                         bool
	}{
		{"our page", "POST", "same-origin", "http://127.0.0.1:8833", true},
		{"our page, older browser", "POST", "", "http://127.0.0.1:8833", true},
		{"our page over https", "POST", "", "https://127.0.0.1:8833", true},
		{"our page behind a proxy", "POST", "same-origin", "https://node.example", true},
		{"not a browser", "POST", "", "", true},
		{"other website", "POST", "cross-site", "https://evil.example", false},
		{"other website, older browser", "POST", "", "http://evil.example", false},
		{"other port", "POST", "same-site", "http://127.0.0.1:8080", false},
		{"other port, older browser", "POST", "", "http://127.0.0.1:8080", false},
		{"sandboxed frame", "POST", "", "null", false},
		{"other method", "PUT", "cross-site", "https://evil.example", false},
		{"link from other website", "GET", "cross-site", "", true},
	} {
		called = false
		r := httptest.NewRequest(x.method, "http://127.0.0.1:8833/cfg", nil)
		r.RemoteAddr = "127.0.0.1:12345"
		if x.site != "" {
			r.Header.Set("Sec-Fetch-Site", x.site)
		}
		if x.origin != "" {
			r.Header.Set("Origin", x.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if called != x.ok || !x.ok && w.Code != http.StatusForbidden {
			t.Error(x.name, "- called:", called, " code:", w.Code)
		}
	}
}
