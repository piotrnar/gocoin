package webui

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/usif"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/utxo"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestPaymentDoesNotBlockWhileFetching checks that the main thread is not being held
// while the spent transactions are downloaded from the web.
func TestPaymentDoesNotBlockWhileFetching(t *testing.T) {
	// a transaction with one P2WPKH output, whose block we do not have
	prv := &btc.Tx{Version: 1, TxIn: []*btc.TxIn{{ScriptSig: []byte{1, 2}}},
		TxOut: []*btc.TxOut{{Value: 100000, Pk_script: append([]byte{0, 20}, bytes.Repeat([]byte{7}, 20)...)}}}
	raw := prv.Serialize()
	prv.SetHash(raw)

	db := utxo.NewUnspentDb(&utxo.NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true, VolatimeMode: true})
	rec := &utxo.UtxoRec{TxID: prv.Hash.Hash, InBlock: 1,
		Outs: []*utxo.UtxoTxOut{{Value: prv.TxOut[0].Value, PKScr: prv.TxOut[0].Pk_script}}}
	if er := db.CommitBlockTxs(&utxo.BlockChanges{Height: 1, AddCnt: 1,
		AddRec: func(i int, r *utxo.UtxoRec) bool {
			if i == 0 {
				*r = *rec
			}
			return i == 0
		}}, make([]byte, 32)); er != nil {
		t.Fatal(er)
	}

	old_chain, old_wallet, old_transport := common.BlockChain, common.WalletON, http.DefaultTransport
	defer func() {
		common.BlockChain, common.WalletON, http.DefaultTransport = old_chain, old_wallet, old_transport
	}()
	common.WalletON = true
	common.BlockChain = &chain.Chain{Blocks: new(chain.BlockDB), Unspent: db}
	common.BlockChain.SetLast(&chain.BlockTreeNode{Height: 1, BlockHash: new(btc.Uint256)})

	// pretend to be the main thread
	var blocked atomic.Bool
	released := make(chan bool)
	go func() {
		lck := <-usif.LocksChan
		blocked.Store(true)
		lck.In.Done()
		lck.Out.Wait()
		blocked.Store(false)
		close(released)
	}()

	var fetched int
	http.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
		fetched++
		// the lock may have been released just now, so give the "main thread" a moment to notice
		for i := 0; i < 100 && blocked.Load(); i++ {
			time.Sleep(time.Millisecond)
		}
		if blocked.Load() {
			t.Error("the main thread is blocked while downloading", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})

	form := url.Values{"outcnt": {"1"}, "txid1": {prv.Hash.String()}, "txvout1": {"0"}, "txout1": {"on"},
		"adr1": {"12c6DSiU4Rq3P4ZxziKxzrL5LmMBrzjrJX"}, "btc1": {"0.0005"}, "txfee": {"0.00001"}, "change": {""}, "tx_seq": {"-3"}}
	r := httptest.NewRequest("POST", "/payment.zip", nil)
	r.Form = form
	w := httptest.NewRecorder()
	dl_payment(w, r)
	<-released

	if fetched == 0 {
		t.Fatal("the transaction has not been downloaded")
	}
	zr, er := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if er != nil {
		t.Fatal(er)
	}
	files := make(map[string][]byte)
	for _, f := range zr.File {
		rd, _ := f.Open()
		files[f.Name], _ = io.ReadAll(rd)
	}
	if !bytes.Equal(files["balance/"+prv.Hash.String()+".tx"], raw) {
		t.Error("wrong raw transaction in the zip")
	}
	dat, _ := hex.DecodeString(string(files["tx2sign.txt"]))
	tx, _ := btc.NewTx(dat)
	if tx == nil || len(tx.TxOut) != 2 || tx.TxOut[0].Value != 50000 || tx.TxOut[1].Value != 49000 ||
		!bytes.Equal(tx.TxOut[1].Pk_script, prv.TxOut[0].Pk_script) {
		t.Error("wrong transaction to sign:", string(files["tx2sign.txt"]))
	}
}
