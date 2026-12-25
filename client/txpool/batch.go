package txpool

import (
	"cmp"
	"slices"
	"time"

	"github.com/piotrnar/gocoin/client/common"
)

// Removing many txs at once (when a block gets mined or the mempool gets full) would be very slow if the fee
// packages were updated after each one of them. On the other hand, rebuilding all the packages and the sorted
// list from scratch takes long if the mempool is big. So we only take apart the packages which the removed txs
// belong to, and when all is done make the new ones, from the txs that are left.

type txsBatch struct {
	touched map[*OneTxToSend]struct{} // txs from the packages that have been taken apart
	resort  []*OneTxToSend            // txs that have no unconfirmed parents anymore, so they may go up the sorted list
	pkgsDel bool
}

var curBatch *txsBatch // not nil when a batch is in progress

// sortingInUse returns true if the sorted list and the packages are up to date, and someone has needed them recently.
func sortingInUse() bool {
	return !SortListDirty && !FeePackagesDirty && time.Since(LastSortingDone) <= AUTO_FEE_PKGS_SUSPEND_AFTER
}

// startBatch must be followed by finishBatch, before TxMutex is unlocked and before any new txs are added.
func startBatch() {
	curBatch = &txsBatch{touched: make(map[*OneTxToSend]struct{})}
}

// takeApart removes all the packages that contain the given tx.
func (b *txsBatch) takeApart(t2s *OneTxToSend) {
	for len(t2s.inPackages) > 0 {
		pkg := t2s.inPackages[0]
		for _, t := range pkg.Txs {
			t.removePkg(pkg)
			b.touched[t] = struct{}{}
		}
		pkg.Txs = nil // finishBatch() will remove it from FeePackages
		b.pkgsDel = true
	}
}

func finishBatch() {
	b := curBatch
	curBatch = nil

	if !SortListDirty {
		// All the descendants must be moved as well, otherwise a tx could end up below its own (better) child
		done := make(map[*OneTxToSend]struct{}, 2*len(b.resort))
		var list []*OneTxToSend
		add := func(t *OneTxToSend) {
			if _, ok := done[t]; !ok {
				done[t] = struct{}{}
				list = append(list, t)
			}
		}
		for _, t := range b.resort {
			if t.isInMap() {
				add(t)
				for _, ch := range t.GetAllChildren() {
					add(ch)
				}
			}
		}
		// Keep the current order, as it has parents before their children
		slices.SortFunc(list, func(a, b *OneTxToSend) int { return cmp.Compare(a.SortRank, b.SortRank) })
		for _, t := range list {
			t.DelFromSort()
		}
		for _, t := range list {
			t.AddToSort()
		}
	}

	if FeePackagesDirty || !b.pkgsDel {
		return
	}
	sta := time.Now()
	FeePackages = slices.DeleteFunc(FeePackages, func(pkg *OneTxsPackage) bool { return pkg.Txs == nil })
	for t := range b.touched {
		if t.isInMap() {
			t.makeOwnPackage()
		}
	}
	feePackagesReSort = true
	RepackagingSinceLastRedoTime += time.Since(sta)
	RepackagingSinceLastRedoCount++
	common.CountSafe("TxPkgsBatch")
}

// makeOwnPackage creates the package that starts with this tx, if there should be such.
func (t2s *OneTxToSend) makeOwnPackage() {
	if t2s.MemInputCnt > 0 || t2s.HasNoChildren() {
		return
	}
	if pandch := t2s.GetItWithAllChildren(); len(pandch) > 1 {
		pkg := &OneTxsPackage{Txs: pandch}
		for _, t := range pandch {
			pkg.Weight += t.Weight()
			pkg.Fee += t.Fee
			t.inPackagesSet(append(t.inPackages, pkg))
		}
		FeePackages = append(FeePackages, pkg)
	}
}
