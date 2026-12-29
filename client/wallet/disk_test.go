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

func randomBalances(cnt int) *addrMap {
	rnd := rand.New(rand.NewSource(1))
	res := newAddrMap(newAddrAllocator(), cnt)
	for i := 0; i < cnt; i++ {
		outs := 1 + rnd.Intn(3)
		if i%1000 == 0 {
			outs = useMapCnt + rnd.Intn(300)
		}
		key := OneAddrIndex(rnd.Uint64())
		for ; outs > 0; outs-- {
			var inp OneAllAddrInp
			rnd.Read(inp[:])
			res.add(key, uint64(rnd.Int63n(1e12)), inp)
		}
	}
	return res
}

func loadOne(dir string, idx int) *addrMap {
	var wg sync.WaitGroup
	allBalances[idx] = nil
	wg.Add(1)
	mem := newAddrAllocator()
	load_map(dir, idx, mem, &wg)
	if allBalances[idx] == nil && mem.Allocs.Load() != 0 {
		panic("memory not freed after an error")
	}
	return allBalances[idx]
}

func saveOne(t *testing.T, fn string, tm *addrMap) {
	if er := save_map(fn, tm); er != nil {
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
		if got := loadOne(dir, 0); got == nil || !reflect.DeepEqual(plain(org), plain(got)) {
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
	btc.WriteVlen(wr, uint64(org.count()))
	org.browse(func(k OneAddrIndex, rec *OneAllAddrBal) {
		binary.Write(wr, binary.LittleEndian, k)
		btc.WriteVarInt(wr, btc.CompressAmount(rec.Value))
		btc.WriteVarInt(wr, uint64(rec.Count()))
		rec.Browse(func(inp *OneAllAddrInp) { wr.Write(inp[:]) })
	})
	wr.Flush()
	os.WriteFile(dir+IDX2SYMB[0], buf.Bytes(), 0600)
	if !reflect.DeepEqual(plain(org), plain(loadOne(dir, 0))) {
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

	var org [IDX_CNT]*addrMap
	for i := range org {
		org[i] = randomBalances(1000 * (i + 1))
	}
	allBalances = org
	if er := SaveBalances(); er != nil {
		t.Fatal(er)
	}
	allBalances = [IDX_CNT]*addrMap{}
	if er := LoadBalances(); er != nil {
		t.Fatal(er)
	}
	for i := range org {
		if !reflect.DeepEqual(plain(org[i]), plain(allBalances[i])) {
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
