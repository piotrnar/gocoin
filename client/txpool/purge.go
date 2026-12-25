package txpool

import (
	"slices"
)

// PURGE_MARGIN_BYTES is how much the mempool may go over its maximum size, before we bring it back to that size.
// Finding the worst txs takes about the same time, no matter how many of them get removed.
const PURGE_MARGIN_BYTES = 200e3

// findWorstTxs returns the groups of txs with the lowest fee rates (starting from the worst one), which together
// take at least the given number of bytes. The second result is the worst group that is not among them (or nil).
//
// It gives the same as taking them from the end of what browseByFee() goes through, but without sorting all the fee
// groups and going through the entire mempool.
func findWorstTxs(need uint64) (worst []*MPFeeRec, next *MPFeeRec) {
	updateListAndPackages()

	// First the txs which are not connected with any others - one more than would be enough
	var singles, chunks []*MPFeeRec
	var size uint64
	var limit *MPFeeRec
	for t := WorstT2S; t != nil; t = t.better {
		if len(t.inPackages) != 0 {
			continue
		}
		rec := &MPFeeRec{Txs: []*OneTxToSend{t}, Weight: uint64(t.Weight()), Fee: t.Fee}
		singles = append(singles, rec)
		if size >= need {
			limit = rec // no need to look at anything that is better than this one
			break
		}
		size += uint64(t.Footprint)
	}

	// Now the groups of connected txs that are not better than the above
	done := make(map[*OneTxToSend]struct{}) // there may be more packages with the same txs
	for _, pkg := range FeePackages {
		pkg_chunks := pkg.getChunks()
		for i := len(pkg_chunks) - 1; i >= 0; i-- { // the last one is the worst
			chunk := pkg_chunks[i]
			if limit != nil && chunk.betterThan(limit.Fee, limit.Weight) {
				break
			}
			if _, ok := done[chunk.Txs[0]]; !ok {
				done[chunk.Txs[0]] = struct{}{}
				chunks = append(chunks, chunk)
			}
		}
	}
	slices.SortFunc(chunks, func(a, b *MPFeeRec) int {
		if b.betterThan(a.Fee, a.Weight) {
			return -1
		}
		if a.betterThan(b.Fee, b.Weight) {
			return 1
		}
		return 0
	})

	for size = 0; len(singles)+len(chunks) > 0; {
		from := &singles
		if len(singles) == 0 || len(chunks) > 0 && !chunks[0].betterThan(singles[0].Fee, singles[0].Weight) {
			from = &chunks
		}
		rec := (*from)[0]
		if size >= need {
			next = rec
			break
		}
		*from = (*from)[1:]
		worst = append(worst, rec)
		for _, t := range rec.Txs {
			size += uint64(t.Footprint)
		}
	}
	return
}

// purgeWorstTxs removes the worst txs, which take (at least) the given number of bytes.
// It also returns the fee rate (in satoshis per 1000 virtual bytes) of the worst ones that have stayed.
func purgeWorstTxs(need uint64) (cnt, bytes, spkb uint64) {
	worst, next := findWorstTxs(need)
	startBatch() // do not update fee packages after each tx, as it would take forever
	for _, rec := range worst {
		for i := len(rec.Txs) - 1; i >= 0; i-- { // children before their parents
			t := rec.Txs[i]
			cnt++
			bytes += uint64(t.Footprint)
			t.Delete(false, 0)
		}
	}
	finishBatch()
	if next != nil {
		spkb = next.spkb()
	}
	return
}
