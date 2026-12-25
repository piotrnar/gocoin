package txpool

import (
	"bytes"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/utxo"
)

// testRandomPool fills the mempool with a random mix of txs (parents, children with one or more parents),
// also removing some of them. Calls the given function after each change.
// The same seed always gives the same sequence of changes.
func testRandomPool(t *testing.T, seed int64, steps int, after func()) {
	type out struct {
		btc.TxPrevOut
		value uint64
		inmem bool
	}
	rnd := rand.New(rand.NewSource(seed))
	db := testSetup()

	// The mempool's size limit is not configured in the tests (it is zero), so removeExcessiveTxs() would
	// remove everything as soon as we get over 1MB. Holding this ticket keeps it off.
	GetMPInProgressTicket <- true
	defer func() { <-GetMPInProgressTicket }()

	// Without this limit most of the txs would end up in one huge cluster, and building the fee packages
	// for it takes ages.
	common.CFG.TXPool.MaxClusterTxs = 25
	defer func() { common.CFG.TXPool.MaxClusterTxs = 0 }()

	var avail []out
	for i := 1; i <= steps; i++ {
		avail = append(avail, out{TxPrevOut: btc.TxPrevOut{Hash: testAddUtxo(db, i, 1000000)}, value: 1000000})
	}
	for step := 0; step < steps; step++ {
		if step%10 == 9 && len(TransactionsToSend) > 0 {
			// remove a random tx (with its children)
			all := make([]*OneTxToSend, 0, len(TransactionsToSend))
			for _, t2s := range TransactionsToSend {
				all = append(all, t2s)
			}
			sort.Slice(all, func(i, j int) bool { // maps are not ordered, and we need the same sequence each time
				return bytes.Compare(all[i].Hash.Hash[:], all[j].Hash.Hash[:]) < 0
			})
			TxMutex.Lock()
			all[rnd.Intn(len(all))].Delete(true, 0)
			TxMutex.Unlock()
			// forget the outputs that cannot be spent anymore
			n := 0
			for _, o := range avail {
				if _, ok := TransactionsToSend[btc.BIdx(o.Hash[:])]; ok || !o.inmem {
					avail[n] = o
					n++
				}
			}
			avail = avail[:n]
		} else {
			var ins []btc.TxPrevOut
			var value uint64
			for cnt := 1 + rnd.Intn(3); cnt > 0 && len(avail) > 0; cnt-- {
				// often take one of the most recent outputs, to get chains of txs, otherwise any of them
				idx := rnd.Intn(len(avail))
				if rnd.Intn(2) == 0 && len(avail) > 8 {
					idx = len(avail) - 1 - rnd.Intn(8)
				}
				ins = append(ins, avail[idx].TxPrevOut)
				value += avail[idx].value
				avail = append(avail[:idx], avail[idx+1:]...)
			}
			value -= uint64(100 + rnd.Intn(20000)) // the fee
			tx := testTx(value/2, 2, ins...)
			if res := testSubmit(tx); res == TX_REJECTED_CLUSTER_BIG {
				continue // its inputs are just not used anymore
			} else if res != 0 {
				t.Fatal("random tx rejected:", ReasonToString(res), "- seed", seed, "step", step, "pool", len(TransactionsToSend))
			}
			avail = append(avail, out{TxPrevOut: btc.TxPrevOut{Hash: tx.Hash.Hash, Vout: 0}, value: value / 2, inmem: true},
				out{TxPrevOut: btc.TxPrevOut{Hash: tx.Hash.Hash, Vout: 1}, value: value / 2, inmem: true})
		}
		if after != nil {
			after()
		}
	}
}

// The fingers must not change where the txs are placed on the sorted list, only how fast we get there.
func TestSortFingers(t *testing.T) {
	defer func(v int) { sortFingerSpacing = v }(sortFingerSpacing)

	run := func(seed int64, spacing int) (order []string) {
		sortFingerSpacing = spacing
		testRandomPool(t, seed, 1500, func() {
			FeePackagesDirty = true // we do not need the packages here, so do not waste time on updating them
			if SortListDirty {
				t.Fatal("sorted list got dirty")
			}
		})

		var prev *OneTxToSend
		fingers := make(map[*OneTxToSend]bool)
		for t2s := BestT2S; t2s != nil; t2s = t2s.worse {
			if prev != nil && (t2s.SortRank <= prev.SortRank || t2s.better != prev) {
				t.Fatal("sorted list broken")
			}
			if t2s.sortFinger {
				fingers[t2s] = true
			}
			order = append(order, t2s.Hash.String())
			prev = t2s
		}
		if prev != WorstT2S || len(order) != len(TransactionsToSend) {
			t.Fatal("sorted list incomplete:", len(order), len(TransactionsToSend))
		}
		TxMutex.Lock()
		bad := VerifyMempoolSort(GetSortedMempool())
		TxMutex.Unlock()
		if bad {
			t.Fatal("child before its parent on the sorted list")
		}

		if len(fingers) != len(sortFingers) {
			t.Fatal("fingers do not match the flags:", len(fingers), len(sortFingers))
		}
		for i, f := range sortFingers {
			if !fingers[f] || f.MemInputCnt != 0 {
				t.Fatal("finger not on the list or it has unconfirmed inputs")
			}
			if i > 0 && (f.SortRank <= sortFingers[i-1].SortRank || isFirstTxBetter(f, sortFingers[i-1])) {
				t.Fatal("fingers not sorted")
			}
		}
		if spacing < 100 && len(sortFingers) < 10 {
			t.Fatal("only", len(sortFingers), "fingers created")
		}
		testMempoolOK(t)

		// building the list from scratch must give working fingers too
		TxMutex.Lock()
		SortListDirty = true
		buildSortedList()
		cnt := len(sortFingers)
		TxMutex.Unlock()
		if spacing < 100 && cnt < 10 {
			t.Fatal("only", cnt, "fingers after rebuilding")
		}
		return
	}

	for seed := int64(1); seed <= 3; seed++ {
		with := run(seed, 3)
		without := run(seed, 1<<30)
		if len(without) < 500 {
			t.Fatal("too few txs in the mempool:", len(without))
		}
		if strings.Join(with, ",") != strings.Join(without, ",") {
			t.Fatal("the order of txs with the fingers is different than without them, seed", seed)
		}
	}
}

// testPackages returns the ids of all the txs from each package, additionally checking the packages.
func testPackages(t *testing.T) map[string]string {
	t.Helper()
	res := make(map[string]string, len(FeePackages))
	for _, pkg := range FeePackages {
		if VerifyMempoolSort(pkg.Txs) {
			t.Fatal("child before its parent in a package")
		}
		ids := make([]string, 0, len(pkg.Txs))
		var fee uint64
		var weight int
		for _, t2s := range pkg.Txs {
			ids = append(ids, t2s.Hash.String()[:16])
			fee += t2s.Fee
			weight += t2s.Weight()
		}
		if fee != pkg.Fee || weight != pkg.Weight {
			t.Fatal("package's fee or weight is wrong")
		}
		sort.Strings(ids)
		res[pkg.Txs[0].Hash.String()] = strings.Join(ids, ",")
	}
	if len(res) != len(FeePackages) {
		t.Fatal("two packages starting with the same tx")
	}
	return res
}

// Fee packages updated on the fly must be the same as when built from scratch.
func TestPackagesUpdate(t *testing.T) {
	snapshot := func() map[string]string { return testPackages(t) }

	var compared, bigger int
	testRandomPool(t, 7, 600, func() {

		TxMutex.Lock()
		defer TxMutex.Unlock()
		if FeePackagesDirty {
			// first call, or the packaging turned itself off as nobody was using it
			GetSortedMempoolRBF()
			return
		}
		if checkFeeList() {
			t.Fatal("fee packages inconsistent")
		}
		updated := snapshot()
		FeePackagesDirty = true
		GetSortedMempoolRBF() // this one builds them from scratch
		rebuilt := snapshot()
		if len(updated) != len(rebuilt) {
			t.Fatal("different number of packages:", len(updated), len(rebuilt))
		}
		for k, v := range rebuilt {
			if updated[k] != v {
				t.Fatal("package", k[:16], "differs\n updated:", updated[k], "\n rebuilt:", v)
			}
		}
		compared++
		for _, pkg := range FeePackages {
			if len(pkg.Txs) > 3 {
				bigger++
			}
		}
	})
	if compared < 400 || bigger == 0 {
		t.Fatal("the test did not check enough:", compared, bigger)
	}
	testMempoolOK(t)
}

// testSortingLikeNew checks that the sorted list and the packages are up to date and as good as when built from scratch.
func testSortingLikeNew(t *testing.T) {
	t.Helper()
	TxMutex.Lock()
	defer TxMutex.Unlock()
	if SortListDirty || FeePackagesDirty {
		t.Fatal("sorting is dirty", SortListDirty, FeePackagesDirty)
	}
	if checkFeeList() || VerifyMempoolSort(GetSortedMempool()) || VerifyMempoolSort(GetSortedMempoolRBF()) {
		t.Fatal("sorting broken")
	}
	var last, prev *OneTxToSend // last is the last one without unconfirmed parents
	var cnt, fingers int
	for t2s := BestT2S; t2s != nil; t2s = t2s.worse {
		if t2s.better != prev || prev != nil && t2s.SortRank <= prev.SortRank {
			t.Fatal("sorted list broken")
		}
		if t2s.MemInputCnt == 0 {
			if last != nil && isFirstTxBetter(t2s, last) {
				t.Fatal("tx at a wrong position")
			}
			last = t2s
		}
		if t2s.sortFinger {
			if sortFingers[fingers] != t2s || t2s.MemInputCnt != 0 {
				t.Fatal("wrong finger")
			}
			fingers++
		}
		prev = t2s
		cnt++
	}
	if prev != WorstT2S || cnt != len(TransactionsToSend) || fingers != len(sortFingers) {
		t.Fatal("sorted list incomplete", cnt, len(TransactionsToSend), fingers, len(sortFingers))
	}

	groups := func() (res []string) {
		for _, r := range GetMempoolFees(1 << 60) {
			ids := make([]string, 0, len(r.Txs))
			for _, x := range r.Txs {
				ids = append(ids, x.Hash.String())
			}
			sort.Strings(ids)
			res = append(res, strings.Join(ids, ","))
		}
		sort.Strings(res)
		return
	}
	pkgs, grps := testPackages(t), groups()
	SortListDirty, FeePackagesDirty = true, true
	new_grps := groups()
	new_pkgs := testPackages(t)
	if len(pkgs) != len(new_pkgs) {
		t.Fatal("different number of packages:", len(pkgs), len(new_pkgs))
	}
	for k, v := range new_pkgs {
		if pkgs[k] != v {
			t.Fatal("package differs", k)
		}
	}
	if strings.Join(grps, "|") != strings.Join(new_grps, "|") {
		t.Fatal("fee groups differ")
	}
}

// testPurge removes the worst txs and checks if they were the right ones, by comparing with what browseByFee() gives.
// Call it with locked TxMutex.
func testPurge(t *testing.T, need uint64) {
	t.Helper()
	defer func() {
		if t.Failed() {
			TxMutex.Unlock() // so the other tests do not hang
		}
	}()
	var all []*MPFeeRec
	if !SortListDirty && !FeePackagesDirty {
		all = GetMempoolFees(1 << 60)
	}
	before := len(TransactionsToSend)
	worst, next := findWorstTxs(need)
	if all == nil {
		all = GetMempoolFees(1 << 60)
	}

	var bytes, last_bytes uint64
	var txs int
	for i, rec := range worst {
		exp := all[len(all)-1-i]
		if rec.betterThan(exp.Fee, exp.Weight) || exp.betterThan(rec.Fee, rec.Weight) {
			t.Fatal("not the worst group", i, rec.spkb(), exp.spkb())
		}
		last_bytes = 0
		for _, x := range rec.Txs {
			last_bytes += uint64(x.Footprint)
			txs++
		}
		bytes += last_bytes
	}
	if bytes < need || bytes-last_bytes >= need {
		t.Fatal("wrong size", need, bytes, last_bytes)
	}
	if exp := all[len(all)-1-len(worst)]; next == nil || next.spkb() != exp.spkb() {
		t.Fatal("wrong fee rate of the next group")
	}

	cnt, size, spkb := purgeWorstTxs(need)
	// taking the packages apart makes the txs a bit smaller, before they get removed
	if int(cnt) != txs || size > bytes || size < bytes*9/10 || spkb != next.spkb() || len(TransactionsToSend) != before-txs {
		t.Fatal("wrong result", cnt, txs, size, bytes)
	}
	for _, rec := range worst {
		for _, x := range rec.Txs {
			if testInPool(x.Tx) {
				t.Fatal("tx not purged")
			}
		}
	}
}

// Removing many txs at once must leave the sorting and the packages like if they were built from scratch.
func TestSortingBatch(t *testing.T) {
	defer func(v int) { sortFingerSpacing = v }(sortFingerSpacing)
	sortFingerSpacing = 5
	var splits int
	for seed := int64(1); seed <= 10; seed++ {
		testRandomPool(t, seed, 800, nil)
		rnd := rand.New(rand.NewSource(seed))
		TxMutex.Lock()
		GetSortedMempoolRBF()
		TxMutex.Unlock()
		for round := 0; round < 6 && len(TransactionsToSend) > 40; round++ {
			TxMutex.Lock()
			sorted := GetSortedMempool()
			if round%2 == 1 { // the mempool got full
				testPurge(t, TransactionsToSendSize/uint64(5+rnd.Intn(100)))
				TxMutex.Unlock()
				testSortingLikeNew(t)
				testMempoolOK(t)
				continue
			}
			var picked []*OneTxToSend
			for i := 0; i < len(sorted)/8; i++ {
				picked = append(picked, sorted[rnd.Intn(len(sorted))])
			}
			mined := withAllParents(picked)
			var txs []*btc.Tx
			var conflict *OneTxToSend
			for _, x := range sorted { // parents first
				if _, ok := mined[x]; ok {
					txs = append(txs, x.Tx)
				} else if x.MemInputCnt == 0 && !x.HasNoChildren() {
					conflict = x
				}
				if len(x.inPackages) > 1 {
					splits++
				}
			}
			TxMutex.Unlock()
			if conflict != nil { // this one gets removed with all its children
				txs = append(txs, testTx(1, 3, conflict.TxIn[0].Input))
			}

			for _, tx := range txs {
				rec := &utxo.UtxoRec{TxID: tx.Hash.Hash, InBlock: 100}
				for _, o := range tx.TxOut {
					rec.Outs = append(rec.Outs, &utxo.UtxoTxOut{PKScr: o.Pk_script, Value: o.Value})
				}
				var k utxo.UtxoKeyType
				copy(k[:], rec.TxID[:])
				common.BlockChain.Unspent.HashMap[k[0]][k] = utxo.Serialize(rec, nil)
			}
			BlockCommitInProgress(true)
			BlockMined(testBlock(txs...))
			if !SortingDisabled {
				t.Fatal("SortingDisabled not restored")
			}
			BlockCommitInProgress(false)
			for _, tx := range txs {
				if testInPool(tx) {
					t.Fatal("mined tx still in the mempool")
				}
			}
			if conflict != nil && testInPool(conflict.Tx) {
				t.Fatal("conflicting tx still in the mempool")
			}
			testSortingLikeNew(t)
			testMempoolOK(t)
		}
	}
	if splits == 0 {
		t.Fatal("no txs with many packages")
	}

	// also when there is nothing to sort by yet, and when everything has to go
	testRandomPool(t, 1, 300, nil)
	TxMutex.Lock()
	SortListDirty, FeePackagesDirty = true, true
	testPurge(t, 1000)
	if _, _, spkb := purgeWorstTxs(1 << 60); spkb != 0 || len(TransactionsToSend) != 0 || len(FeePackages) != 0 || BestT2S != nil {
		t.Fatal("mempool not empty", spkb, len(TransactionsToSend))
	}
	if worst, next := findWorstTxs(1); worst != nil || next != nil {
		t.Fatal("found txs in an empty mempool")
	}
	TxMutex.Unlock()
	testMempoolOK(t)

	// if nobody is using the sorting, do not waste time on it
	testRandomPool(t, 1, 100, nil)
	TxMutex.Lock()
	tx := GetSortedMempoolRBF()[0].Tx
	LastSortingDone = time.Now().Add(-2 * AUTO_FEE_PKGS_SUSPEND_AFTER)
	TxMutex.Unlock()
	BlockMined(testBlock(tx))
	if !FeePackagesDirty {
		t.Fatal("packages updated, even though not needed")
	}
}
