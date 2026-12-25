package txpool

import (
	"os"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

func TestMempoolCorruptFile(t *testing.T) {
	const cnt = 300 // enough to have them parsed by parallel tasks

	db := testSetup()
	common.GocoinHomeDir = t.TempDir() + string(os.PathSeparator)
	common.Last.Block = &chain.BlockTreeNode{BlockHash: btc.NewUint256(make([]byte, 32))}
	defer func() { common.Last.Block = nil }()

	for i := 1; i <= cnt; i++ {
		if testSubmit(testTx(90000, 1, testOut(testAddUtxo(db, i, 100000), 0))) != 0 {
			t.Fatal("tx rejected")
		}
	}
	testSubmit(testTx(500, 1, btc.TxPrevOut{Hash: [32]byte{9, 9, 9}, Vout: 0})) // goes to the rejected ones
	size, weight := TransactionsToSendSize, TransactionsToSendWeight

	fn := common.GocoinHomeDir + MEMPOOL_FILE_NAME
	MempoolSave(true)
	good, er := os.ReadFile(fn)
	if er != nil {
		t.Fatal(er.Error())
	}
	if !MempoolLoad() || len(TransactionsToSend) != cnt || len(TransactionsRejected) != 1 {
		t.Fatal("good file not loaded")
	}
	if TransactionsToSendSize != size || TransactionsToSendWeight != weight {
		t.Fatal("size or weight changed after loading")
	}
	testMempoolOK(t)

	bad_tx := append([]byte(nil), good...)
	bad_tx[32+5+3+1+4] = 0xfc // number of inputs in the first tx
	files := [][]byte{nil, bad_tx}
	for le := 10; le < len(good)-1-len(END_MARKER); le += len(good) / 20 {
		files = append(files, good[:le])
	}
	for i, dat := range files {
		os.WriteFile(fn, dat, 0600)
		if MempoolLoad() {
			t.Error(i, "corrupt file loaded")
		}
		if len(TransactionsToSend) != 0 || len(TransactionsRejected) != 0 || len(SpentOutputs) != 0 || TransactionsToSendSize != 0 {
			t.Error(i, "mempool not empty after a failed load")
		}
	}
}

// /dev/full accepts opening, but returns "no space left" for each write.
func TestMempoolSaveError(t *testing.T) {
	if _, er := os.Stat("/dev/full"); er != nil {
		t.Skip("no /dev/full")
	}
	testSetup()
	common.GocoinHomeDir = t.TempDir() + string(os.PathSeparator)
	common.Last.Block = &chain.BlockTreeNode{BlockHash: btc.NewUint256(make([]byte, 32))}
	defer func() { common.Last.Block = nil }()

	fn := common.GocoinHomeDir + MEMPOOL_FILE_NAME
	if er := os.Symlink("/dev/full", fn); er != nil {
		t.Skip(er.Error())
	}
	MempoolSave(true)
	if _, er := os.Lstat(fn); !os.IsNotExist(er) {
		t.Error("incomplete file not removed")
	}
}
