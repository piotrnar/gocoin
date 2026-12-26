package rpcapi

// test it with:
// curl --user someuser:somepass --data-binary '{"method":"Arith.Add","params":[{"A":7,"B":1}],"id":0}' -H 'content-type: text/plain;' http://127.0.0.1:8222/

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"

	"github.com/piotrnar/gocoin/client/common"
)

type RpcError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

type RpcResponse struct {
	Id     interface{} `json:"id"`
	Result interface{} `json:"result"`
	Error  interface{} `json:"error"`
}

type RpcCommand struct {
	Id     interface{} `json:"id"`
	Params interface{} `json:"params"`
	Method string      `json:"method"`
}

func process_rpc(b []byte) (out []byte) {
	os.WriteFile("rpc_cmd.json", b, 0777)
	ex_cmd := exec.Command("C:\\Tools\\DEV\\Git\\mingw64\\bin\\curl.EXE",
		"--user", "gocoinrpc:gocoinpwd", "--data-binary", "@rpc_cmd.json", "http://127.0.0.1:18332/")
	out, _ = ex_cmd.Output()
	return
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="jsonrpc"`)
	w.WriteHeader(http.StatusUnauthorized)
}

func my_handler(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok {
		fmt.Println("No HTTP Authentication data")
		unauthorized(w)
		return
	}
	if u != common.CFG.RPC.Username {
		fmt.Println("HTTP Authentication: bad username")
		unauthorized(w)
		return
	}
	if p != common.CFG.RPC.Password {
		fmt.Println("HTTP Authentication: bad password")
		unauthorized(w)
		return
	}
	//fmt.Println("========================handler", r.Method, r.URL.String(), u, p, ok, "=================")
	b, e := io.ReadAll(r.Body)
	if e != nil {
		fmt.Println(e.Error())
		return
	}

	var RpcCmd RpcCommand
	jd := json.NewDecoder(bytes.NewReader(b))
	jd.UseNumber()
	e = jd.Decode(&RpcCmd)
	if e != nil {
		fmt.Println(e.Error())
	}

	var resp RpcResponse
	resp.Id = RpcCmd.Id
	//fmt.Println("------------------------------ RPC command:", RpcCmd.Method, "---------------------------------------------")
	switch RpcCmd.Method {
	case "getblocktemplate":
		var resp_my RpcGetBlockTemplateResp
		resp_my.Id = RpcCmd.Id
		GetNextBlockTemplate(&resp_my.Result)

		if false {
			var resp_ok RpcGetBlockTemplateResp
			bitcoind_result := process_rpc(b)
			//ioutil.WriteFile("getblocktemplate_resp.json", bitcoind_result, 0777)

			//fmt.Print("getblocktemplate...")

			jd = json.NewDecoder(bytes.NewReader(bitcoind_result))
			jd.UseNumber()
			jd.Decode(&resp_ok)

			if resp_my.Result.PreviousBlockHash != resp_ok.Result.PreviousBlockHash {
				fmt.Println("satoshi @", resp_ok.Result.PreviousBlockHash, resp_ok.Result.Height)
				fmt.Println("gocoin  @", resp_my.Result.PreviousBlockHash, resp_my.Result.Height)
			} else {
				fmt.Println(".", len(resp_my.Result.Transactions), resp_my.Result.Coinbasevalue)
				if resp_my.Result.Mintime != resp_ok.Result.Mintime {
					fmt.Println("\007Mintime:", resp_my.Result.Mintime, resp_ok.Result.Mintime)
				}
				if resp_my.Result.Bits != resp_ok.Result.Bits {
					fmt.Println("\007Bits:", resp_my.Result.Bits, resp_ok.Result.Bits)
				}
				if resp_my.Result.Target != resp_ok.Result.Target {
					fmt.Println("\007Target:", resp_my.Result.Target, resp_ok.Result.Target)
				}
			}
		}

		b, _ = json.Marshal(&resp_my)
		//os.WriteFile("json/"+RpcCmd.Method+"_resp_my.json", b, 0777)
		w.Write(append(b, 0x0a))
		//fmt.Println(" ... ", string(b))
		return

	case "getwork":
		var resp_my RpcGetWorkResp
		resp_my.Id = RpcCmd.Id
		//fmt.Println("geting work...", DO_SEGWIT, WAIT_FOR_SECONDS, DO_NOT_SUBMIT)
		switch uu := RpcCmd.Params.(type) {
		case []interface{}:
			if len(uu) >= 1 {
				data, ok := uu[0].(string)
				if !ok {
					resp.Error = RpcError{Code: -32602, Message: "invalid params"}
					goto send_response
				}
				if currently_worked_block == nil {
					fmt.Println("work submited, but no work in progress")
					resp.Error = RpcError{Code: -32602, Message: "no work in progress"}
					goto send_response
				}
				d, err := hex.DecodeString(data)
				if err != nil {
					fmt.Println(err.Error())
					resp.Error = RpcError{Code: -32602, Message: "invalid params"}
					goto send_response
				}
				if len(d) < 80 || len(d)%4 != 0 {
					resp.Error = RpcError{Code: -32602, Message: "invalid params"}
					goto send_response
				}
				swap32(d)
				currently_worked_block.Raw = d[:80]
				SubmitWork(currently_worked_block)
				currently_worked_block = nil
				resp.Result = true
				goto send_response
			}
		default:
			fmt.Println("***something else")
		}
		GetWork(&resp_my)
		b, _ = json.Marshal(&resp_my)
		w.Write(append(b, 0x0a))
		//fmt.Println(" ... ", string(b))
		return

	case "getmininginfo":
		//fmt.Println("getmininginfo...")
		var rm RpcGetMiningInfoResp
		rm.Id = RpcCmd.Id
		rm.Result = mining_info
		b, _ = json.Marshal(&rm)
		w.Write(append(b, 0x0a))
		//fmt.Println(" ... ", string(b))
		return

	case "validateaddress":
		switch uu := RpcCmd.Params.(type) {
		case []interface{}:
			if len(uu) == 1 {
				if addr, ok := uu[0].(string); ok {
					resp.Result = ValidateAddress(addr)
				} else {
					resp.Error = RpcError{Code: -32602, Message: "invalid params"}
				}
			} else {
				resp.Error = RpcError{Code: -32602, Message: "invalid params"}
			}
		default:
			fmt.Println("unexpected type", uu)
			resp.Error = RpcError{Code: -32602, Message: "invalid params"}
		}

	case "submitblock":
		fmt.Println("_________________________SH__________________________________")
		//os.WriteFile("submitblock.json", b, 0777)
		SubmitBlock(&RpcCmd, &resp, b)

	default:
		fmt.Println("Method:", RpcCmd.Method, len(b))
		//w.Write(bitcoind_result)
		resp.Error = RpcError{Code: -32601, Message: "Method not found"}
	}

send_response:
	b, e = json.Marshal(&resp)
	if e != nil {
		fmt.Println("json.Marshal(&resp):", e.Error())
	}

	//ioutil.WriteFile(RpcCmd.Method+"_resp.json", b, 0777)
	w.Write(append(b, 0x0a))
}

func StartServer(port uint32) {
	fmt.Println("Starting RPC server at port", port)
	mux := http.NewServeMux()
	mux.HandleFunc("/", my_handler)
	if err := http.ListenAndServe(fmt.Sprint(":", port), mux); err != nil {
		fmt.Println("ERROR: RPC server is not available:", err.Error())
	}
}
