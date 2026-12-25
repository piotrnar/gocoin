package wallet

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"math/rand"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/utxo"
)

func randomBalances(cnt int) map[OneAddrIndex]*OneAllAddrBal {
	rnd := rand.New(rand.NewSource(1))
	res := make(map[OneAddrIndex]*OneAllAddrBal, cnt)
	for i := 0; i < cnt; i++ {
		rec := &OneAllAddrBal{Value: uint64(rnd.Int63n(21e14))}
		outs := 1 + rnd.Intn(3)
		if i%1000 == 0 {
			outs = useMapCnt + rnd.Intn(300)
			rec.unspMap = make(map[OneAllAddrInp]struct{})
		}
		for ; outs > 0; outs-- {
			var inp OneAllAddrInp
			rnd.Read(inp[:])
			if rec.unspMap != nil {
				rec.unspMap[inp] = struct{}{}
			} else {
				rec.unsp = append(rec.unsp, inp)
			}
		}
		res[OneAddrIndex(rnd.Uint64())] = rec
	}
	return res
}

func loadOne(dir string, idx int) map[OneAddrIndex]*OneAllAddrBal {
	var wg sync.WaitGroup
	allBalances[idx] = nil
	wg.Add(1)
	load_map(dir, idx, &wg)
	return allBalances[idx]
}

func saveOne(t *testing.T, fn string, tm map[OneAddrIndex]*OneAllAddrBal) {
	var wg sync.WaitGroup
	wg.Add(1)
	if er := save_map(fn, tm, &wg); er != nil {
		t.Fatal(er)
	}
}

func setupTest(t *testing.T) string {
	oldCnt, oldBal := useMapCnt, allBalances
	useMapCnt = 100
	t.Cleanup(func() { useMapCnt, allBalances = oldCnt, oldBal })
	return t.TempDir() + string(os.PathSeparator)
}

func TestSaveLoad(t *testing.T) {
	dir := setupTest(t)
	for _, cnt := range []int{0, 1, diskBatchLen - 1, diskBatchLen, diskBatchLen + 1, 100000} {
		org := randomBalances(cnt)
		saveOne(t, dir+IDX2SYMB[0], org)
		if got := loadOne(dir, 0); got == nil || !reflect.DeepEqual(org, got) {
			t.Error("loaded balances differ from the saved ones, count", cnt)
		}
	}
}

// Files made by the previous versions must still load.
func TestLoadFileFormat(t *testing.T) {
	dir := setupTest(t)
	org := randomBalances(5000)
	buf := new(bytes.Buffer)
	wr := bufio.NewWriter(buf)
	btc.WriteVlen(wr, uint64(len(org)))
	for k, rec := range org {
		binary.Write(wr, binary.LittleEndian, k)
		btc.WriteVarInt(wr, btc.CompressAmount(rec.Value))
		btc.WriteVarInt(wr, uint64(rec.Count()))
		rec.Browse(func(inp *OneAllAddrInp) { wr.Write(inp[:]) })
	}
	wr.Flush()
	os.WriteFile(dir+IDX2SYMB[0], buf.Bytes(), 0600)
	if !reflect.DeepEqual(org, loadOne(dir, 0)) {
		t.Error("loaded balances differ from the original ones")
	}
}

// Goes through all the maps, using the same functions as the client does.
func TestSaveLoadBalances(t *testing.T) {
	dir := setupTest(t)
	oldHome, oldBlock, oldChain, oldSave := common.GocoinHomeDir, common.Last.Block, common.BlockChain, common.CFG.AllBalances.SaveBalances
	oldMapCnt, oldFname := common.CFG.AllBalances.UseMapCnt, LAST_SAVED_FNAME
	defer func() {
		common.GocoinHomeDir, common.Last.Block, common.BlockChain, common.CFG.AllBalances.SaveBalances = oldHome, oldBlock, oldChain, oldSave
		common.CFG.AllBalances.UseMapCnt, LAST_SAVED_FNAME = oldMapCnt, oldFname
		common.Set(&common.WalletON, false)
	}()
	common.GocoinHomeDir = dir
	common.Last.Block = &chain.BlockTreeNode{Height: 1, BlockHash: btc.NewUint256(make([]byte, 32))}
	common.BlockChain = &chain.Chain{Unspent: &utxo.UnspentDB{}}
	common.CFG.AllBalances.SaveBalances = true
	common.CFG.AllBalances.UseMapCnt = uint32(useMapCnt)
	common.Set(&common.WalletON, true)
	LAST_SAVED_FNAME = ""

	var org [IDX_CNT]map[OneAddrIndex]*OneAllAddrBal
	for i := range org {
		org[i] = randomBalances(1000 * (i + 1))
	}
	allBalances = org
	if er := SaveBalances(); er != nil {
		t.Fatal(er)
	}
	allBalances = [IDX_CNT]map[OneAddrIndex]*OneAllAddrBal{}
	if er := LoadBalances(); er != nil {
		t.Fatal(er)
	}
	for i := range org {
		if !reflect.DeepEqual(org[i], allBalances[i]) {
			t.Error(IDX2SYMB[i], "differs after loading")
		}
	}
}

func TestLoadCorrupt(t *testing.T) {
	dir := setupTest(t)
	fn := dir + IDX2SYMB[0]
	saveOne(t, fn, randomBalances(5000))
	dat, _ := os.ReadFile(fn)
	for _, le := range []int{0, 1, 3, 10, len(dat) / 2, len(dat) - 1} {
		os.WriteFile(fn, dat[:le], 0600)
		if loadOne(dir, 0) != nil {
			t.Error("incomplete file accepted, length", le)
		}
	}
	os.WriteFile(fn, bytes.Repeat([]byte{0xff}, 1000), 0600)
	if loadOne(dir, 0) != nil {
		t.Error("garbage file accepted")
	}
}
