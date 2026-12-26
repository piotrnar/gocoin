package rpcapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
)

func TestRpcHandler(t *testing.T) {
	old := common.CFG.RPC
	defer func() { common.CFG.RPC = old }()
	common.CFG.RPC.Username, common.CFG.RPC.Password = "user", "pass"

	call := func(user, pass string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"method":"getmininginfo","params":[],"id":"abc"}`))
		if user != "" {
			r.SetBasicAuth(user, pass)
		}
		w := httptest.NewRecorder()
		my_handler(w, r)
		return w
	}
	for _, x := range [][2]string{{"", ""}, {"user", "bad"}, {"bad", "pass"}} {
		if w := call(x[0], x[1]); w.Code != http.StatusUnauthorized || w.Body.Len() != 0 {
			t.Error(x, "- code:", w.Code)
		}
	}
	var resp RpcResponse
	w := call("user", "pass")
	if er := json.Unmarshal(w.Body.Bytes(), &resp); er != nil || w.Code != http.StatusOK || resp.Id != "abc" {
		t.Error("wrong response:", w.Code, resp.Id, er)
	}
}
