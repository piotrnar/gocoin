package rpcapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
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

func TestSubmitBlockResult(t *testing.T) {
	for _, params := range []string{`[]`, `[""]`, `[1]`, `["zz"]`, `{}`, `["00"]`} {
		var cmd RpcCommand
		var resp RpcResponse
		json.Unmarshal([]byte(`{"params":`+params+`}`), &cmd)
		if SubmitBlock(&cmd, &resp, nil); resp.Error == nil || resp.Result != nil {
			t.Error(params, "- result:", resp.Result, " error:", resp.Error)
		}
	}

	var cmd RpcCommand
	json.Unmarshal([]byte(`{"params":["`+strings.Repeat("00", 81)+`"]}`), &cmd)
	for _, x := range []struct{ er, result string }{{"", "null"}, {"some error - RPC_Result:bad-xxx", `"bad-xxx"`}} {
		go func() { // this is what the main thread does
			bl := <-RpcBlocks
			bl.Error = x.er
			bl.Done.Done()
		}()
		var resp RpcResponse
		SubmitBlock(&cmd, &resp, nil)
		if res, _ := json.Marshal(resp.Result); string(res) != x.result || resp.Error != nil {
			t.Error("result:", string(res), " expected:", x.result, " error:", resp.Error)
		}
		bl, _ := btc.NewBlock(make([]byte, 81))
		delReceivedBlock(bl.Hash)
	}
}
