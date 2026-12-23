package network

import (
	"bytes"
	"crypto/rand"
	"sort"
	"time"

	"github.com/piotrnar/gocoin/client/common"
)

const (
	PingHistoryLength        = 20
	PingAssumedIfUnsupported = 4999 // ms
	PingAssumedIfUnknown     = 9999 // ms
)

func (c *OneConnection) HandlePong(pl []byte) {
	if pl != nil {
		if !bytes.Equal(pl, c.PingInProgress) {
			common.CountSafe("PongMismatch")
			return
		}
		common.CountSafe("PongOK")
		c.ExpireHeadersAndGetData(nil, c.X.PingSentCnt)
	} else {
		common.CountSafe("PongTimeout")
	}
	ms := time.Since(c.LastPingSent) / time.Millisecond
	if ms == 0 {
		//fmt.Println(c.ConnID, "Ping returned after 0ms")
		ms = 1
	}
	c.Mutex.Lock()
	c.X.PingHistory[c.X.PingHistoryIdx] = int(ms)
	c.X.PingHistoryIdx = (c.X.PingHistoryIdx + 1) % PingHistoryLength
	c.PingInProgress = nil
	c.Mutex.Unlock()
}

// GetAveragePing returns the (median) average ping.
// Make sure to call it within c.Mutex.Lock().
func (c *OneConnection) GetAveragePing() int {
	if !c.X.VersionReceived {
		return 0
	}
	if doingChainSync() {
		return int(c.X.BlockDowloadTime / time.Millisecond)
	}
	if c.Node.Version > 60000 {
		var pgs [PingHistoryLength]int
		var act_len int
		for _, p := range c.X.PingHistory {
			if p != 0 {
				pgs[act_len] = p
				act_len++
			}
		}
		if act_len == 0 {
			return PingAssumedIfUnknown
		}
		sort.Ints(pgs[:act_len])
		return pgs[act_len/2]
	} else {
		return PingAssumedIfUnsupported
	}
}

type SortedConnections []struct {
	Conn          *OneConnection
	Ping          int
	BlockCount    int
	TxsCount      int
	MinutesOnline int
	Special       bool
}

// GetSortedConnections returns the slowest peers first.
// Make sure to call it with locked Mutex_net.
func GetSortedConnections() (list SortedConnections, any_ping bool) {
	if len(OpenCons) == 0 {
		return
	}
	now := time.Now()
	tlist := make(SortedConnections, len(OpenCons))
	var cnt int
	for _, v := range OpenCons {
		v.Mutex.Lock()
		v.expireBlockStats(now)
		tlist[cnt].Conn = v
		tlist[cnt].Ping = v.GetAveragePing()
		tlist[cnt].BlockCount = len(v.blocksreceived)
		tlist[cnt].TxsCount = v.X.TxsReceived
		tlist[cnt].Special = v.X.IsSpecial || v.X.Authorized
		if !v.X.VersionReceived || v.X.ConnectedAt.IsZero() {
			tlist[cnt].MinutesOnline = 0
		} else {
			tlist[cnt].MinutesOnline = int(now.Sub(v.X.ConnectedAt) / time.Minute)
		}
		v.Mutex.Unlock()
		if tlist[cnt].Ping > 0 {
			any_ping = true
		}
		cnt++
	}
	if doingChainSync() {
		sort.Slice(tlist, func(i, j int) bool {
			if tlist[i].BlockCount == tlist[j].BlockCount {
				return tlist[i].Ping > tlist[j].Ping
			}
			return tlist[i].BlockCount < tlist[j].BlockCount
			/*if tlist[i].BlockCount == 0 || tlist[j].BlockCount == 0 || tlist[i].Ping == tlist[j].Ping {
				return tlist[i].BlockCount < tlist[j].BlockCount
			}
			return tlist[i].Ping > tlist[j].Ping*/
		})
		list = tlist
	} else {
		list = make(SortedConnections, len(tlist))
		var ignore_bcnt bool // otherwise count blocks
		var idx, best_idx, bcnt, best_bcnt, best_tcnt, best_ping int

		for idx = len(list) - 1; idx >= 0; idx-- {
			best_idx = -1
			for i, v := range tlist {
				if v.Conn == nil {
					continue
				}
				if best_idx < 0 {
					best_idx = i
					best_tcnt = v.TxsCount
					best_bcnt = v.BlockCount
					best_ping = v.Ping
				} else {
					if ignore_bcnt {
						bcnt = best_bcnt
					} else {
						bcnt = v.BlockCount
					}
					if best_bcnt < bcnt ||
						best_bcnt == bcnt && best_tcnt < v.TxsCount ||
						best_bcnt == bcnt && best_tcnt == v.TxsCount && best_ping > v.Ping {
						best_bcnt = v.BlockCount
						best_tcnt = v.TxsCount
						best_ping = v.Ping
						best_idx = i
					}
				}
			}
			list[idx] = tlist[best_idx]
			tlist[best_idx].Conn = nil
			ignore_bcnt = !ignore_bcnt
		}
	}
	return
}

// drop_worst_peer should be called only when OutConsActive >= MaxOutCons.
// With only_slow (for the chain sync) it drops only a peer which within the last minute
// has delivered less than half of the average, but it does not wait for its immunity to end.
func drop_worst_peer(only_slow bool) (dropped bool) {
	var list SortedConnections
	var any_ping bool

	Mutex_net.Lock()
	defer Mutex_net.Unlock()

	list, any_ping = GetSortedConnections()
	if !any_ping { // if "list" is empty "any_ping" will also be false
		return
	}

	immunity_minutes := ImmunityMinutes()
	var slow_below int
	if only_slow {
		immunity_minutes = 1
		for _, v := range list {
			slow_below += v.BlockCount
		}
		slow_below /= 2 * len(list)
	}
	in_dropped := InConsActive < common.Get(&common.CFG.Net.MaxInCons)-2
	out_dropped := OutConsActive < common.Get(&common.CFG.Net.MaxOutCons)-2
	for _, v := range list {
		if in_dropped && out_dropped || only_slow && v.BlockCount >= slow_below {
			return
		}

		if v.Conn.X.Incomming {
			if in_dropped {
				continue
			}
		} else {
			if out_dropped {
				continue
			}
		}

		if v.MinutesOnline < immunity_minutes {
			continue
		}
		if v.Special || v.Conn.drop {
			continue
		}

		if v.Conn.X.Incomming {
			common.CountSafe("PeerInDropped")
			in_dropped = true
		} else {
			common.CountSafe("PeerOutDropped")
			out_dropped = true
		}
		v.Conn.Mutex.Lock()
		v.Conn.drop = true // we want it to disconnect after all equested blocks are received
		v.Conn.Mutex.Unlock()
		dropped = true
		//fmt.Println(v.Conn.ConnID, v.Conn.PeerAddr.Ip(), "with ping", v.Ping, "ms and", v.BlockCount, "blocks should drop")
	}
	return
}

func (c *OneConnection) TryPing(now time.Time) bool {
	if c.Node.Version <= 60000 {
		return false // insufficient protocol version
	}

	if doingChainSync() {
		return false // we do not ping during IBD
	}

	pingdur := common.Get(&common.PingPeerEvery)
	if pingdur == 0 {
		return false // pinging disabled in global config
	}

	if now.Sub(c.LastPingSent) < pingdur {
		return false // not yet...
	}

	if c.PingInProgress != nil {
		c.HandlePong(nil) // this will set PingInProgress to nil
	}

	c.Mutex.Lock()
	bip := len(c.GetBlockInProgress)
	c.Mutex.Unlock()
	if bip > 0 {
		common.CountSafe("PingHelpBIP")
		c.cntLockInc("PingHelpBIP")
		return false
	}

	c.X.PingSentCnt++
	c.PingInProgress = make([]byte, 8)
	rand.Read(c.PingInProgress[:])
	c.SendRawMsg("ping", c.PingInProgress, false)
	c.LastPingSent = time.Now()
	//fmt.Println(c.PeerAddr.Ip(), "ping...")
	return true
}

func ImmunityMinutes() int {
	if doingChainSync() {
		return 3 // give them 3 minutes to prove themselves
	}
	return int(common.Get(&common.CFG.DropPeers.ImmunityMinutes))
}
