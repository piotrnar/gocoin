package webui

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

func TestWwwVersion(t *testing.T) {
	dir, er := os.Getwd()
	if er != nil {
		t.Fatal(er)
	}
	defer os.Chdir(dir)
	os.Chdir(t.TempDir())
	os.MkdirAll("www/static", 0700)
	os.MkdirAll("www/templ", 0700)
	os.WriteFile("www/static/spa.js", []byte("1"), 0600)
	os.WriteFile("www/templ/page_head.html", []byte("a?v={WWW_VERSION} b?v={WWW_VERSION}"), 0600)

	// the page head shows the average fee, which needs some block
	common.BlockChain = &chain.Chain{Blocks: new(chain.BlockDB)}
	common.Last.Block = &chain.BlockTreeNode{BlockHash: new(btc.Uint256)}

	old := www_version()
	os.Chtimes("www/static/spa.js", time.Now(), time.Now().Add(time.Minute))
	ver := www_version()
	if ver == old {
		t.Error("the version has not changed with the file")
	}

	w := httptest.NewRecorder()
	write_html_head(w, httptest.NewRequest("GET", "/net", nil))
	if s := w.Body.String(); s != "a?v="+ver+" b?v="+ver {
		t.Error("wrong page head:", s)
	}

	r := httptest.NewRequest("GET", "/net", nil)
	r.Header.Set("X-Gocoin-SPA", "1")
	w = httptest.NewRecorder()
	write_html_head(w, r)
	if s := w.Body.String(); !strings.Contains(s, "spa_head_loaded('"+ver+"')") {
		t.Error("no version in the head of a single page:", s)
	}

	w = httptest.NewRecorder()
	static_files().ServeHTTP(w, httptest.NewRequest("GET", "/static/spa.js?v="+ver, nil))
	if w.Body.String() != "1" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Error("wrong static file:", w.Body.String(), w.Header())
	}
}
