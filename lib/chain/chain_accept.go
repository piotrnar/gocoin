package chain

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/sys"
	"github.com/piotrnar/gocoin/lib/script"
	"github.com/piotrnar/gocoin/lib/utxo"
)

// TrustedTxChecker is meant to speed up verifying transactions that had
// been verified already by the client while being taken to its memory pool
var TrustedTxChecker func(*btc.Tx) bool

func (ch *Chain) ProcessBlockTransactions(bl *btc.Block, height, lknown uint32) (changes *utxo.BlockChanges, sigopscost uint32, e error) {
	changes = new(utxo.BlockChanges)
	changes.Height = height
	changes.LastKnownHeight = lknown
	sigopscost, e = ch.commitTxs(bl, changes)
	return
}

// AcceptBlock either appends a new block at the end of the existing chain
// in which case it also applies all the transactions to the unspent database.
// If the block does is not the heighest, it is added to the chain, but maked
// as an orphan - its transaction will be verified only if the chain would swap
// to its branch later on.
func (ch *Chain) AcceptBlock(bl *btc.Block) (e error) {
	ch.BlockIndexAccess.Lock()
	cur := ch.AcceptHeader(bl)
	ch.BlockIndexAccess.Unlock()
	return ch.CommitBlock(bl, cur)
}

// Make sure to call this function with ch.BlockIndexAccess locked
func (ch *Chain) AcceptHeader(bl *btc.Block) (cur *BlockTreeNode) {
	prevblk, ok := ch.BlockIndex[btc.NewUint256(bl.ParentHash()).BIdx()]
	if !ok {
		panic("This should not happen")
	}

	// create new BlockTreeNode
	cur = new(BlockTreeNode)
	cur.BlockHash = bl.Hash
	cur.Parent = prevblk
	cur.Height = prevblk.Height + 1
	copy(cur.BlockHeader[:], bl.Raw[:80])

	// Add this block to the block index
	prevblk.addChild(cur)
	ch.BlockIndex[cur.BlockHash.BIdx()] = cur

	return
}

func (ch *Chain) CommitBlock(bl *btc.Block, cur *BlockTreeNode) (e error) {
	cur.BlockSize = uint32(len(bl.Raw))
	cur.TxCount = uint32(bl.TxCount)
	if ch.LastBlock() == cur.Parent {
		// The head of out chain - apply the transactions
		var changes *utxo.BlockChanges
		var sigopscost uint32
		changes, sigopscost, e = ch.ProcessBlockTransactions(bl, cur.Height, bl.LastKnownHeight)
		if e != nil {
			// ProcessBlockTransactions failed, so trash the block.
			//fmt.Println("ProcessBlockTransactionsA", cur.BlockHash.String(), cur.Height, e.Error())
			ch.BlockIndexAccess.Lock()
			cur.Parent.delChild(cur)
			delete(ch.BlockIndex, cur.BlockHash.BIdx())
			ch.BlockIndexAccess.Unlock()
		} else {
			cur.SigopsCost = sigopscost
			// ProcessBlockTransactions succeeded, so save the block as "trusted".
			bl.Trusted.Set()
			ch.Blocks.BlockAdd(cur.Height, bl)
			// Apply the block's trabnsactions to the unspent database:
			ch.Unspent.CommitBlockTxs(changes, bl.Hash.Hash[:])
			ch.SetLast(cur) // Advance the head
			if ch.CB.BlockMinedCB != nil {
				ch.CB.BlockMinedCB(bl)
			}
		}
		bl.Clean()
	} else {
		// The block's parent is not the current head of the chain...

		// Save the block, though do not mark it as "trusted" just yet
		ch.Blocks.BlockAdd(cur.Height, bl)

		// If it has more POW than the current head, move the head to it
		if cur.MorePOW(ch.LastBlock()) {
			ch.MoveToBlock(cur)
			if ch.LastBlock() != cur {
				e = errors.New("CommitBlock: MoveToBlock failed")
			}
		} else {
			if !ch.testnet() {
				fmt.Println("Orphaned block", bl.Hash.String(), cur.Height)
			}
		}
	}

	return
}

// enforceBIP30 tells whether transactions of the block at the given height must be checked
// for not overwriting the existing ones that have not been fully spent (BIP30).
// Since BIP34 a coinbase (so also any other tx) cannot have the same ID as an earlier one,
// until the height at which the number that BIP34 puts in the coinbase could match
// a script of some coinbase mined before BIP34 (BIP34ImpliesBIP30Limit).
// Unlike satoshi's client, we assume that the block at BIP34Height is the known one.
func (ch *Chain) enforceBIP30(height uint32, hash *btc.Uint256) bool {
	if ch.testnet4() && ch.testnet() {
		return true // BIP34 was active from the first block, with no reference block hash
	}
	if height >= BIP34ImpliesBIP30Limit {
		return true
	}
	if height > ch.Consensus.BIP34Height {
		return false
	}
	if !ch.testnet() {
		// The two blocks that had violated the rule before it was introduced
		switch height {
		case 91842:
			return hash.String() != "00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8e300e0caec"
		case 91880:
			return hash.String() != "00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a38084ccb7cd721"
		}
	}
	return true
}

// blockTx has the sums calculated for a block's transaction
type blockTx struct {
	outs_sum uint64        // total value of the outputs
	ins_sum  atomic.Uint64 // total value of the inputs
	ins_left atomic.Int32  // number of the inputs not processed yet
}

// blockInput is an input of a block's transaction
type blockInput struct {
	in     *btc.TxIn
	out    *btc.TxOut // the output that it spends
	db_out btc.TxOut  // out points here, if the output comes from the UTXO db
}

// spentRecs collects the UTXO records spent by the block (with the keys starting from specific bytes)
type spentRecs struct {
	sync.Mutex
	list  []utxo.SpentRec
	index map[utxo.UtxoKeyType]int // position in the list
	outs  []bool                   // SpentRec.Outs of the new records are cut out from here
	round uint64                   // the content is outdated if different from commitBuffers.round
	_     [40]byte                 // keep each mutex in a different line of the CPU's cache
}

// commitBuffers are re-used by commitTxs() for each block, as allocating them every time is slow
type commitBuffers struct {
	txs        []blockTx
	inputs     []blockInput
	spent_outs []uint32 // for each of the block's outputs: 1 if already spent
	spent_recs [64]spentRecs
	spent_list []utxo.SpentRec // content of all the spent_recs
	round      uint64          // increased for each block

	mutex   sync.Mutex // for the fields below
	err     error      // the problem found with the transactions
	err_idx int        // index of the (first) transaction that caused it

	ins_sum, outs_sum atomic.Uint64 // of the entire block, without the coinbase's input
	sigops            atomic.Uint32
}

// setError sets the error to be returned for the block, unless there already is one from an earlier transaction
func (buf *commitBuffers) setError(tx_idx int, er error) {
	buf.mutex.Lock()
	if buf.err == nil || tx_idx < buf.err_idx {
		buf.err, buf.err_idx = er, tx_idx
	}
	buf.mutex.Unlock()
}

// checkOutputs sums up the values of the transaction's outputs and counts their sigops
func checkOutputs(tx *btc.Tx) (sum uint64, sigops uint32, er error) {
	for _, out := range tx.TxOut {
		sigops += uint32(btc.WITNESS_SCALE_FACTOR * btc.GetSigOpCount(out.Pk_script, false))
		// Make sure the sum cannot wrap around. This is also enforced by
		// CheckTransaction(), but that one is skipped for trusted blocks.
		if out.Value > btc.MAX_MONEY {
			er = errors.New("commitTxs(): txout.Value too high - RPC_Result:bad-txns-vout-toolarge")
			return
		}
		sum += out.Value
		if sum > btc.MAX_MONEY {
			er = errors.New("commitTxs(): txout total too high - RPC_Result:bad-txns-txouttotal-toolarge")
			return
		}
	}
	return
}

// resize returns a slice of the given length, using the memory of the old one if possible.
// The content of the returned slice is undefined.
func resize[T any](old []T, le int) []T {
	if cap(old) < le {
		return make([]T, le, le+le/4)
	}
	return old[:le]
}

// findInput finds the output spent by the given input
func (ch *Chain) findInput(bl *btc.Block, tx_idx, idx int, height uint32) error {
	buf := &ch.commit_buf
	in := &buf.inputs[idx].in.Input
	out := &buf.inputs[idx].db_out

	// First check if it comes from one of the preceding transactions of this block
	if src, ok := bl.TxIndex.ByHash[in.Hash]; ok && src < tx_idx {
		if int64(in.Vout) >= int64(len(bl.Txs[src].TxOut)) {
			fmt.Println("Vout too big", len(bl.Txs[src].TxOut), in.String())
			return errors.New("vout too big")
		}
		if src == 0 {
			return errors.New("Cannot spend block's own coinbase in TxID: " + btc.NewUint256(in.Hash[:]).String())
		}
		if !atomic.CompareAndSwapUint32(&buf.spent_outs[bl.TxIndex.OutsBefore[src]+int(in.Vout)], 0, 1) {
			fmt.Println("Vout already spent", in.String())
			return errors.New("vout already spent")
		}
		buf.inputs[idx].out = bl.Txs[src].TxOut[in.Vout]
		return nil
	}

	if !ch.Unspent.UnspentGetTo(in, out) {
		return errors.New("Unknown input TxID: " + btc.NewUint256(in.Hash[:]).String())
	}
	buf.inputs[idx].out = out
	if out.WasCoinbase && height-out.BlockHeight < COINBASE_MATURITY {
		return errors.New("Trying to spend prematured coinbase: " + btc.NewUint256(in.Hash[:]).String())
	}
	if !buf.spent_recs[int(in.Hash[0])%len(buf.spent_recs)].add(buf.round, in, out) {
		fmt.Println("txin", in.String(), "already spent in this block")
		return errors.New("double spend inside the block")
	}
	return nil
}

// add marks the given output from the UTXO db as spent. Returns false if it was spent already.
func (sr *spentRecs) add(round uint64, in *btc.TxPrevOut, out *btc.TxOut) bool {
	key := utxo.UtxoKeyType(in.Hash[:utxo.UtxoIdxLen])
	outs_cnt := int(out.VoutCount)

	sr.Lock()
	defer sr.Unlock()
	if sr.round != round {
		if sr.round = round; sr.index == nil {
			sr.index = make(map[utxo.UtxoKeyType]int)
		}
		clear(sr.index)
		sr.list = sr.list[:0]
	}
	idx, ok := sr.index[key]
	if !ok {
		if len(sr.outs) < outs_cnt {
			sr.outs = make([]bool, max(1024, outs_cnt))
		}
		idx = len(sr.list)
		sr.index[key] = idx
		sr.list = append(sr.list, utxo.SpentRec{Key: key, Outs: sr.outs[:outs_cnt:outs_cnt]})
		sr.outs = sr.outs[outs_cnt:]
	}
	spent := &sr.list[idx].Outs[in.Vout]
	if *spent {
		return false
	}
	*spent = true
	return true
}

// checkTxs finds all the outputs spent by the block and does all the checks of its transactions,
// except from verifying the scripts and the things that are not checked for trusted blocks.
// Big blocks are split between parallel tasks, as most of the time needed to find a record in
// the UTXO db is waiting for the memory. For the same reason, this is the only place that goes
// through all the inputs and outputs (when the block is trusted). It fills ch.commit_buf.
func (ch *Chain) checkTxs(bl *btc.Block, height uint32) error {
	buf := &ch.commit_buf

	if bl.TxIndex == nil {
		bl.BuildTxIndex()
	}
	ins_before := bl.TxIndex.InsBefore
	ins_cnt, outs_cnt := ins_before[len(bl.Txs)], bl.TxIndex.OutsBefore[len(bl.Txs)]

	buf.txs = resize(buf.txs, len(bl.Txs))
	buf.inputs = resize(buf.inputs, ins_cnt)
	buf.spent_outs = resize(buf.spent_outs, outs_cnt)
	clear(buf.spent_outs)
	buf.round++
	for i := range buf.txs {
		ins := ins_before[i+1] - ins_before[i]
		buf.txs[i].ins_sum.Store(0)
		buf.txs[i].ins_left.Store(int32(ins))
		if i > 0 && ins == 0 {
			return errors.New("commitTxs(): vin empty - RPC_Result:bad-txns-vin-empty")
		}
	}

	coinbase := bl.Txs[0]
	coinbase.AllocVerVars()
	outs_sum, sigops, er := checkOutputs(coinbase)
	sigops += uint32(btc.WITNESS_SCALE_FACTOR * btc.GetSigOpCount(coinbase.TxIn[0].ScriptSig, false))
	buf.err, buf.err_idx = er, 0
	buf.ins_sum.Store(0)
	buf.outs_sum.Store(outs_sum)
	buf.sigops.Store(sigops)

	sys.Parallel(ins_cnt, 32, 128, func(from, to int) {
		var all_ins, all_outs uint64
		var all_sigops uint32

		// start from the transaction that the first input belongs to
		tx_idx := sort.Search(len(bl.Txs), func(i int) bool { return ins_before[i+1] > from })
		for i := from; i < to; tx_idx++ {
			tx := bl.Txs[tx_idx]
			info := &buf.txs[tx_idx]
			first := i
			if i == ins_before[tx_idx] { // whoever does the first input, does also the outputs
				tx.AllocVerVars()
				sum, sigops, er := checkOutputs(tx)
				if er != nil {
					buf.setError(tx_idx, er)
					return
				}
				info.outs_sum = sum
				all_sigops += sigops
			}

			var sum uint64
			for ; i < to && i < ins_before[tx_idx+1]; i++ {
				idx := i - ins_before[tx_idx]
				in := tx.TxIn[idx]
				buf.inputs[i].in = in
				if er := ch.findInput(bl, tx_idx, i, height); er != nil {
					buf.setError(tx_idx, er)
					return
				}

				out := buf.inputs[i].out
				sum += out.Value
				all_sigops += uint32(btc.WITNESS_SCALE_FACTOR * btc.GetSigOpCount(in.ScriptSig, false))
				if (bl.VerifyFlags&script.VER_P2SH) != 0 && btc.IsP2SH(out.Pk_script) {
					all_sigops += uint32(btc.WITNESS_SCALE_FACTOR * btc.GetP2SHSigOpCount(in.ScriptSig))
				}
				if (bl.VerifyFlags & script.VER_WITNESS) != 0 {
					all_sigops += uint32(tx.CountWitnessSigOps(idx, out.Pk_script))
				}
			}
			info.ins_sum.Add(sum)
			if info.ins_left.Add(int32(first-i)) != 0 {
				continue // some other task is still working on this transaction, so it will finish it
			}
			sum = info.ins_sum.Load() // only now it is complete

			if sum > btc.MAX_MONEY {
				buf.setError(tx_idx, errors.New("commitTxs(): input values out of range - RPC_Result:bad-txns-inputvalues-outofrange"))
				return
			}
			if info.outs_sum > sum {
				buf.setError(tx_idx, fmt.Errorf("more spent (%.8f) than at the input (%.8f) in TX %s",
					float64(info.outs_sum)/1e8, float64(sum)/1e8, tx.Hash.String()))
				return
			}
			tx.CalculatedFee = sum - info.outs_sum
			all_ins += sum
			all_outs += info.outs_sum
		}

		buf.sigops.Add(all_sigops)
		if buf.ins_sum.Add(all_ins) > btc.MAX_MONEY || buf.outs_sum.Add(all_outs) > btc.MAX_MONEY {
			buf.setError(len(bl.Txs), errors.New("commitTxs(): block values out of range - RPC_Result:bad-txns-inputvalues-outofrange"))
		}
	})
	return buf.err
}

// setSpent fills changes.DeledTxs (and changes.UndoData, if needed) after checkTxs() has succeeded
func (buf *commitBuffers) setSpent(changes *utxo.BlockChanges) {
	list := buf.spent_list[:0]
	for i := range buf.spent_recs {
		if sr := &buf.spent_recs[i]; sr.round == buf.round {
			list = append(list, sr.list...)
		}
	}
	buf.spent_list, changes.DeledTxs = list, list

	if changes.UndoData == nil {
		return
	}
	for i := range buf.inputs {
		in, out := &buf.inputs[i].in.Input, buf.inputs[i].out
		if out != &buf.inputs[i].db_out {
			continue // comes from the same block
		}
		urec := changes.UndoData[in.Hash]
		if urec == nil {
			urec = &utxo.UtxoRec{TxID: in.Hash, Coinbase: out.WasCoinbase, InBlock: out.BlockHeight}
			urec.Outs = make([]*utxo.UtxoTxOut, out.VoutCount)
			changes.UndoData[in.Hash] = urec
		}
		urec.Outs[in.Vout] = &utxo.UtxoTxOut{Value: out.Value, PKScr: slices.Clone(out.Pk_script)}
	}
}

// getUtxoRec fills the record to be added to the UTXO db for the given transaction.
// Returns false if all its outputs have already been spent.
func getUtxoRec(tx *btc.Tx, spent []uint32, height uint32, rec *utxo.UtxoRec) (any_out bool) {
	for i, out := range tx.TxOut {
		if spent[i] != 0 {
			continue
		}
		if !any_out {
			any_out = true
			rec.TxID, rec.Coinbase, rec.InBlock = tx.Hash.Hash, out.WasCoinbase, height
			rec.Reset(len(tx.TxOut))
		}
		rec.SetOut(i, out.Value, out.Pk_script)
	}
	return
}

// commitTxs is ususually the most time consuming process when applying a new block.
func (ch *Chain) commitTxs(bl *btc.Block, changes *utxo.BlockChanges) (sigopscost uint32, e error) {
	if changes.Height+ch.Unspent.UnwindBufLen >= changes.LastKnownHeight {
		changes.UndoData = make(map[[32]byte]*utxo.UtxoRec)
	}

	var seq_locks seqLocks
	check_seq_locks := (bl.VerifyFlags & script.VER_CSV) != 0
	check_bip30 := !bl.Trusted.Get() && ch.enforceBIP30(changes.Height, bl.Hash)

	var wg sync.WaitGroup
	var wait4compl bool
	var ver_err_cnt uint32

	// The scripts are verified by a fixed number of workers (started when the first one is needed)
	type verJob struct {
		tx  *btc.Tx
		idx int
	}
	var ver_jobs chan verJob
	var ver_abort atomic.Bool

	defer func() { // this is for when it returns from inside the range bl.Txs loop
		if ver_jobs != nil {
			if e != nil {
				ver_abort.Store(true) // the block is invalid anyway, so skip the scripts still waiting
			}
			close(ver_jobs) // this makes the workers exit, after they are done with the queue
		}
		if wait4compl {
			wg.Wait()
		}
	}()

	// BIP30 - do not allow overwriting of a transaction that still has unspent outputs
	if check_bip30 {
		for _, tx := range bl.Txs {
			if !ch.Unspent.TxPresent(&tx.Hash) {
				continue
			}
			po := btc.TxPrevOut{Hash: tx.Hash.Hash}
			for j := range tx.TxOut {
				// satoshi's client does not keep unspendable outputs in its UTXO set, so skip them
				if scr := tx.TxOut[j].Pk_script; len(scr) > 0 && scr[0] == btc.OP_RETURN || len(scr) > script.MAX_SCRIPT_SIZE {
					continue
				}
				if po.Vout = uint32(j); ch.Unspent.UnspentGet(&po) != nil {
					e = errors.New("commitTxs(): tried to overwrite transaction " + tx.Hash.String() + " - RPC_Result:bad-txns-BIP30")
					return
				}
			}
		}
	}

	// The UTXO db does not change until the block is commited, so get all the inputs at once
	if e = ch.checkTxs(bl, changes.Height); e != nil {
		return
	}
	buf := &ch.commit_buf
	sigopscost = buf.sigops.Load()

	buf.setSpent(changes)

	// For coinbase tx we need to check (like satoshi) whether the script size is between 2 and 100 bytes
	// (Previously we made sure in CheckBlock() that this was a coinbase type tx)
	if le := len(bl.Txs[0].TxIn[0].ScriptSig); le < 2 || le > 100 {
		e = errors.New(fmt.Sprint("Coinbase script has a wrong length ", le))
		return
	}

	if !bl.Trusted.Get() {
		for i, tx := range bl.Txs[1:] {
			tx_trusted := TrustedTxChecker != nil && TrustedTxChecker(tx)
			if !tx_trusted {
				tx.Spent_outputs = make([]*btc.TxOut, len(tx.TxIn))
			}

			// first collect all the inputs
			first_in := bl.TxIndex.InsBefore[i+1]
			for j, in := range tx.TxIn {
				inp := &buf.inputs[first_in+j]
				if !tx_trusted {
					tx.Spent_outputs[j] = inp.out
				}

				// BIP68 - relative lock-time of version 2 (or higher) transactions
				if check_seq_locks && tx.Version >= 2 {
					coin_height := changes.Height
					if inp.out == &inp.db_out {
						coin_height = inp.out.BlockHeight
					}
					seq_locks.add(in.Sequence, coin_height)
				}
			}

			// second, verify the scrips:
			if !tx_trusted { // run VerifyTxScript() in parallel tasks
				if ver_jobs == nil {
					workers := runtime.GOMAXPROCS(0)
					ver_jobs = make(chan verJob, 16*workers)
					for ; workers > 0; workers-- {
						go func() {
							for job := range ver_jobs {
								tx, i := job.tx, job.idx
								if !ver_abort.Load() && !script.VerifyTxScript(tx.Spent_outputs[i].Pk_script,
									&script.SigChecker{Amount: tx.Spent_outputs[i].Value, Idx: i, Tx: tx}, bl.VerifyFlags) {
									atomic.AddUint32(&ver_err_cnt, 1)
								}
								wg.Done()
							}
						}()
					}
				}
				wait4compl = true
				for j := range tx.TxIn {
					wg.Add(1)
					ver_jobs <- verJob{tx: tx, idx: j}
				}
			}
		}

		wait4compl = false
		wg.Wait()
		if ver_err_cnt > 0 {
			fmt.Println("VerifyScript failed", ver_err_cnt, "time (s)")
			e = errors.New(fmt.Sprint("VerifyScripts failed ", ver_err_cnt, "time (s)"))
			return
		}
		if check_seq_locks {
			if e = ch.checkSequenceLocks(&seq_locks, changes.Height); e != nil {
				return
			}
		}
	}

	sumblockin, sumblockout := buf.ins_sum.Load()+btc.GetBlockReward(changes.Height), buf.outs_sum.Load()
	if sumblockin < sumblockout { // could do it only for non-trusted blocks but this check is cheap
		e = fmt.Errorf("out:%d > in:%d", sumblockout, sumblockin)
		return
	}

	if sigopscost > btc.MAX_BLOCK_SIGOPS_COST {
		// could do it only for non-trusted blocks but this check is cheap
		// (we had to calculate sigopscost for the caller anyway)
		e = errors.New("commitTxs(): too many sigops - RPC_Result:bad-blk-sigops")
		return
	}

	changes.AddCnt = len(bl.Txs)
	changes.AddRec = func(i int, rec *utxo.UtxoRec) bool {
		return getUtxoRec(bl.Txs[i], buf.spent_outs[bl.TxIndex.OutsBefore[i]:], changes.Height, rec)
	}

	return
}

// CheckTransactions checks transactions for consistency and finality.
// Return nil if OK, otherwise a descripive error.
func CheckTransactions(txs []*btc.Tx, height, btime uint32) (res error) {
	check := func(tx *btc.Tx) error {
		if er := tx.CheckTransaction(); er != nil {
			return er
		}
		if !tx.IsFinal(height, btime) {
			return errors.New("CheckTransactions() : not-final transaction - RPC_Result:bad-txns-nonfinal")
		}
		return nil
	}

	// Checking one tx takes very little, so do not start more tasks than it is worth.
	const min_txs_per_task = 256
	tasks := runtime.GOMAXPROCS(0)
	if n := len(txs) / min_txs_per_task; n < tasks {
		tasks = n
	}
	if tasks < 2 {
		for _, tx := range txs {
			if res = check(tx); res != nil {
				return
			}
		}
		return
	}

	var wg sync.WaitGroup
	var mut sync.Mutex
	var abort atomic.Bool // set when an error has already been reported

	per_task := (len(txs) + tasks - 1) / tasks
	for offs := 0; offs < len(txs); offs += per_task {
		end := offs + per_task
		if end > len(txs) {
			end = len(txs)
		}
		wg.Add(1)
		go func(txs []*btc.Tx) {
			defer wg.Done()
			for _, tx := range txs {
				if abort.Load() {
					return
				}
				if er := check(tx); er != nil {
					abort.Store(true)
					mut.Lock()
					if res == nil {
						res = er
					}
					mut.Unlock()
					return
				}
			}
		}(txs[offs:end])
	}
	wg.Wait() // wait for all the goroutines to complete

	return
}
