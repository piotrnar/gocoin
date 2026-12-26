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

func TestRpcHandlerInvalidParams(t *testing.T) {
	old := common.CFG.RPC
	oldBlock := currently_worked_block
	defer func() {
		common.CFG.RPC = old
		currently_worked_block = oldBlock
	}()
	common.CFG.RPC.Username, common.CFG.RPC.Password = "user", "pass"

	call := func(body string) RpcResponse {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.SetBasicAuth("user", "pass")
		w := httptest.NewRecorder()
		my_handler(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("HTTP %d for %s", w.Code, body)
		}
		var resp RpcResponse
		if er := json.Unmarshal(w.Body.Bytes(), &resp); er != nil {
			t.Fatalf("bad JSON %q for %s: %v", w.Body.String(), body, er)
		}
		if resp.Id != "abc" {
			t.Fatalf("wrong id %v for %s", resp.Id, body)
		}
		return resp
	}
	assertInvalidParams := func(body string) {
		resp := call(body)
		rpcErr, ok := resp.Error.(map[string]interface{})
		if !ok || rpcErr["code"] != float64(-32602) {
			t.Errorf("expected -32602 for %s, got %v", body, resp.Error)
		}
	}

	// Non-string params used to panic on the unchecked uu[0].(string) assertions.
	for _, body := range []string{
		`{"method":"validateaddress","params":[123],"id":"abc"}`,
		`{"method":"validateaddress","params":[{}],"id":"abc"}`,
		`{"method":"validateaddress","params":[],"id":"abc"}`,
		`{"method":"validateaddress","params":"1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa","id":"abc"}`,
		`{"method":"getwork","params":[42],"id":"abc"}`,
		`{"method":"getwork","params":[{"a":1}],"id":"abc"}`,
	} {
		assertInvalidParams(body)
	}

	// A valid string param still returns a normal result.
	resp := call(`{"method":"validateaddress","params":["1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"],"id":"abc"}`)
	if resp.Error != nil || resp.Result == nil {
		t.Errorf("expected a valid address response, got %+v", resp)
	}

	// getwork with no block in progress used to return an empty body.
	currently_worked_block = nil
	assertInvalidParams(`{"method":"getwork","params":["00000001"],"id":"abc"}`)

	// Malformed or too-short hex data used to panic in hex.DecodeString, swap32 or d[:80].
	currently_worked_block = new(btc.Block)
	for _, body := range []string{
		`{"method":"getwork","params":["zzzz"],"id":"abc"}`,
		`{"method":"getwork","params":["aabb"],"id":"abc"}`,
		`{"method":"getwork","params":["0000"],"id":"abc"}`,
	} {
		assertInvalidParams(body)
	}
	if currently_worked_block == nil {
		t.Error("currently_worked_block should stay set on invalid data")
	}
}
