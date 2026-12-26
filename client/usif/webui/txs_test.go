package webui

import (
	"net/http/httptest"
	"testing"

	"github.com/piotrnar/gocoin/client/usif"
)

// TestLoadTxOnlyByPost checks that a link cannot load a transaction to our mempool.
func TestLoadTxOnlyByPost(t *testing.T) {
	loaded := make(chan bool, 1)
	go func() {
		req := <-usif.UiChannel
		loaded <- true
		req.Handler("not a tx")
	}()
	page := []byte("<!--TX_LOAD-->")
	for _, method := range []string{"GET", "POST"} {
		r := httptest.NewRequest(method, "/txs?rawtx=01020304", nil)
		r.ParseForm()
		txs_page_modify(r, &page)
		if got := len(loaded) == 1; got != (method == "POST") {
			t.Error(method, "- tx loaded:", got)
		}
	}
}
