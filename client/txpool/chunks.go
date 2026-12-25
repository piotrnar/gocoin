package txpool

import (
	"bytes"
	"math/bits"
	"slices"
)

// withAllParents returns the given txs along with all their unconfirmed parents (and their parents...).
func withAllParents(txs []*OneTxToSend) (res map[*OneTxToSend]struct{}) {
	res = make(map[*OneTxToSend]struct{}, len(txs))
	todo := make([]*OneTxToSend, 0, len(txs))
	add := func(t2s *OneTxToSend) {
		if _, ok := res[t2s]; !ok && t2s != nil {
			res[t2s] = struct{}{}
			todo = append(todo, t2s)
		}
	}
	for _, t2s := range txs {
		add(t2s)
	}
	for idx := 0; idx < len(todo); idx++ {
		for i, meminput := range todo[idx].MemInputs {
			if meminput {
				add(getMempoolTx(&todo[idx].TxIn[i].Input.Hash))
			}
		}
	}
	return
}

// getFeeChunks puts the given txs in the order in which they should be mined (parents before their children) and
// splits them into chunks. A chunk is a group of txs which are worth mining together, e.g. a parent with a low
// fee and the child that pays for it. Each chunk has a lower fee rate than the previous one.
// Unconfirmed parents that are not among the given txs are ignored.
//
// It keeps on taking the tx that has the highest fee rate when counted together with all its remaining parents.
// The result may not be the best possible one in some complex cases, but it is always correct.
func getFeeChunks(txs []*OneTxToSend) (chunks []*MPFeeRec) {
	n := len(txs)
	words := (n + 63) / 64

	// The result depends on the order of the txs, so make sure that the same txs always give the same one
	txs = slices.Clone(txs)
	slices.SortFunc(txs, func(a, b *OneTxToSend) int {
		if isFirstTxBetter(a, b) {
			return -1
		}
		if isFirstTxBetter(b, a) {
			return 1
		}
		return bytes.Compare(a.Hash.Hash[:], b.Hash.Hash[:])
	})

	// Put parents before their children and make bitmaps of all the parents for each tx (including itself)
	sorted := make([]*OneTxToSend, 0, n)
	parents := make([]uint64, n*words)
	pos := make(map[*OneTxToSend]int, n) // position in sorted, or -1 if not there yet
	for _, t2s := range txs {
		pos[t2s] = -1
	}
	var visit func(*OneTxToSend) int
	visit = func(t2s *OneTxToSend) int {
		var direct []int
		for i, meminput := range t2s.MemInputs {
			if meminput {
				par := getMempoolTx(&t2s.TxIn[i].Input.Hash)
				if p, ok := pos[par]; ok {
					if p < 0 {
						p = visit(par)
					}
					direct = append(direct, p)
				}
			}
		}
		me := len(sorted)
		sorted = append(sorted, t2s)
		pos[t2s] = me
		set := parents[me*words : (me+1)*words]
		set[me/64] |= 1 << (me % 64)
		for _, p := range direct {
			for w, v := range parents[p*words : (p+1)*words] {
				set[w] |= v
			}
		}
		return me
	}
	for _, t2s := range txs {
		if pos[t2s] < 0 {
			visit(t2s)
		}
	}

	// Sum up the fees and weights of each tx with all its parents
	fees := make([]uint64, n)
	weights := make([]uint64, n)
	children := make([]uint64, n*words)
	for i := range sorted {
		for w, v := range parents[i*words : (i+1)*words] {
			for ; v != 0; v &= v - 1 {
				p := 64*w + bits.TrailingZeros64(v)
				fees[i] += sorted[p].Fee
				weights[i] += uint64(sorted[p].Weight())
				children[p*words+i/64] |= 1 << (i % 64)
			}
		}
	}

	taken := make([]bool, n)
	for left := n; left > 0; {
		best := -1
		for i := range sorted {
			if !taken[i] && (best < 0 || fees[i]*weights[best] > fees[best]*weights[i]) {
				best = i
			}
		}
		for w, v := range parents[best*words : (best+1)*words] {
			for ; v != 0; v &= v - 1 {
				p := 64*w + bits.TrailingZeros64(v)
				if taken[p] {
					continue
				}
				taken[p] = true
				left--
				t2s := sorted[p]
				weight := uint64(t2s.Weight())
				for cw, cv := range children[p*words : (p+1)*words] {
					for ; cv != 0; cv &= cv - 1 {
						c := 64*cw + bits.TrailingZeros64(cv)
						fees[c] -= t2s.Fee
						weights[c] -= weight
					}
				}

				// Add it as a new chunk and join it with the previous ones, as long as it is not worse than them
				chunks = append(chunks, &MPFeeRec{Txs: []*OneTxToSend{t2s}, Weight: weight, Fee: t2s.Fee})
				for len(chunks) > 1 {
					last, prev := chunks[len(chunks)-1], chunks[len(chunks)-2]
					if prev.betterThan(last.Fee, last.Weight) {
						break
					}
					prev.Txs = append(prev.Txs, last.Txs...)
					prev.Weight += last.Weight
					prev.Fee += last.Fee
					chunks = chunks[:len(chunks)-1]
				}
			}
		}
	}
	return
}
