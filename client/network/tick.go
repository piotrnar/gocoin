package network

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

var (
	TCPServerStarted   bool
	next_drop_peer     time.Time
	next_clean_hammers time.Time
	next_tcp_server    time.Time // do not try to start the TCP server before that (protected by Mutex_net)

	NextConnectFriends time.Time = time.Now()
	AuthPubkeys        [][]byte
	SpecialAgents      []string
	SpecialIPs         [][4]byte
	FriendsAccess      sync.Mutex

	GetMPInProgressConnID sys.SyncInt

	// unix time of when we last received anything from any peer
	lastNetData atomic.Int64

	// cached lists of the peers to connect to (only used by NetworkTick)
	alivePeers       peersdb.ManyPeers
	untriedPeers     peersdb.ManyPeers
	peersToTryMask   uint64
	peersToTryExpire time.Time
)

const (
	peersToTryPeriod = 15 * time.Second
	networkOkPeriod  = 30 * time.Second // if we got no data for that long, it may be our network that is down

	tcpServerRetryPeriod = time.Minute // if we could not listen on the TCP port, try again after that time
)

// networkOk returns true if we have recently been receiving data from any peer.
func networkOk() bool {
	return time.Now().Unix()-lastNetData.Load() < int64(networkOkPeriod/time.Second)
}

// useUntriedPeer decides whether the next connection should be made to a peer we have not
// connected to before. First we fill half of the slots with the peers that we know,
// to get connected quickly, and then we give the new ones 20% of chance.
func useUntriedPeer(alive, untried int, conn_cnt, max_cnt uint32) bool {
	if alive == 0 || untried == 0 {
		return alive == 0
	}
	return conn_cnt >= max_cnt/2 && rand.Int31n(5) == 0
}

// choosePeerToConnect returns nil if there is nobody to connect to.
func choosePeerToConnect(now time.Time, services uint64, conn_cnt, max_cnt uint32) *peersdb.PeerAddr {
	// This one goes through the entire DB and sorts the result, so do not do it with each tick.
	if len(alivePeers)+len(untriedPeers) == 0 || services != peersToTryMask || now.After(peersToTryExpire) {
		alivePeers, untriedPeers = peersdb.GetPeersToTry(128, services, ConnectionActive)
		peersToTryMask = services
		peersToTryExpire = now.Add(peersToTryPeriod)
	}
	for len(alivePeers)+len(untriedPeers) > 0 {
		list := &alivePeers
		if useUntriedPeer(len(alivePeers), len(untriedPeers), conn_cnt, max_cnt) {
			list = &untriedPeers
		}
		// take a random one from the best 32, so we do not always end up with the same peers
		idx := rand.Intn(min(32, len(*list)))
		ad := (*list)[idx]
		*list = append((*list)[:idx], (*list)[idx+1:]...)
		// it may have changed since we made the list
		if ad = ad.Reload(); ad != nil && !ConnectionActive(ad) {
			return ad
		}
	}
	return nil
}

// call with unlocked c.Mutex
func (c *OneConnection) ExpireHeadersAndGetData(now *time.Time, curr_ping_cnt uint64) {
	var disconnect string

	c.Mutex.Lock()
	/*if c.X.Debug {
		fmt.Println(c.ConnID, "- ExpireHeadersAndGetData", curr_ping_cnt, c.X.GetHeadersSentAtPingCnt, c.X.GetHeadersInProgress, len(c.GetBlockInProgress))
	}*/

	if c.X.GetHeadersInProgress {
		var err string
		if curr_ping_cnt > c.X.GetHeadersSentAtPingCnt {
			err = "GetHeadersPong"
		} else if now != nil && now.After(c.X.GetHeadersTimeOutAt) {
			err = "GetHeadersTimeout"
		}
		if err != "" {
			// GetHeaders timeout accured
			c.X.GetHeadersInProgress = false
			c.X.LastHeadersEmpty = true
			c.X.AllHeadersReceived = true
			common.CountSafe(err)
			disconnect = err
		}
	}
	c.Mutex.Unlock()

	// never lock network.MutexRcv within (*OneConnection).Mutex as it can cause a deadlock
	MutexRcv.Lock()
	c.Mutex.Lock()
	for k, v := range c.GetBlockInProgress {
		if curr_ping_cnt > v.SentAtPingCnt {
			common.CountSafe("BlockInprogNotfound")
			c.cntInc("BlockNotFound")
		} else if now != nil && now.Sub(v.start) > BlockDownloadTimeout {
			common.CountSafe("BlockInprogTimeout")
			c.cntInc("BlockTimeout")
		} else {
			continue
		}
		c.X.BlocksExpired++
		delete(c.GetBlockInProgress, k)
		// runCleanup() will not see this record anymore, so release the block here
		blockDlAborted(k)
		if now == nil {
			disconnect = "BlockDlPongExp"
		} else {
			disconnect = "BlockDlTimeout"
		}
	}
	c.Mutex.Unlock()
	MutexRcv.Unlock()

	if disconnect != "" {
		common.CountSafe(disconnect)
		if c.X.IsSpecial {
			common.CountSafe(disconnect + "Spec")
			c.cntLockInc(disconnect)
		} else {
			c.Disconnect(true, disconnect)
		}
	}
}

func (c *OneConnection) expireBlockStats(now time.Time) {
	var block_expire_every time.Duration
	if doingChainSync() {
		block_expire_every = time.Minute
	} else {
		block_expire_every = common.Get(&common.BlockExpireEvery)
	}
	// Expire BlocksReceived counter
	if len(c.blocksreceived) > 0 {
		expire_before := now.Add(-block_expire_every)
		var remove_blocks_cnt uint64
		for _, br := range c.blocksreceived {
			if br.After(expire_before) {
				break
			}
			remove_blocks_cnt++
		}
		if remove_blocks_cnt > 0 {
			c.blocksreceived = c.blocksreceived[remove_blocks_cnt:]
			common.CountSafeAdd("BlksRcvdExpired", remove_blocks_cnt)
		}
	}
}

func (c *OneConnection) Tick(now time.Time) {
	c.Mutex.Lock()
	c.X.Ticks++
	if common.NoCounters.Get() && len(c.counters) > 0 {
		c.counters = make(map[string]uint64) // reset all the counters
	}
	c.Mutex.Unlock()

	if !c.X.VersionReceived {
		// Wait only certain amount of time for the version message
		if c.X.ConnectedAt.Add(VersionMsgTimeout).Before(now) {
			c.Disconnect(true, "VersionTimeout")
			common.CountSafe("NetVersionTout")
			return
		}
		// Until we receive version message, do nothing more.
		return
	}

	var new_sec bool
	if tck := now.Unix(); c.lastSec != tck {
		// these opertions will only be done once a second
		new_sec = true // keep this for later (to try a ping)
		c.lastSec = tck

		// If we have not received any data for some time, disconnect
		if now.Sub(c.X.LastDataGot) > NoDataTimeout {
			c.Disconnect(true, "NoDataTimeout")
			common.CountSafe("NetNoDataTout")
			return
		}

		if len(c.GetMP) > 0 && !doingChainSync() {
			// See if to send "getmp" command
			if c.takeGetMPTicket() {
				// ticket received - check for the request...
				if c.SendGetMP() != nil {
					// SendGetMP() failed - clear the global flag/channel
					c.releaseGetMPTicket()
					c.clearGetMPRequest()
				}
			} // else: failed to get the ticket - just do nothing
		}

		c.expire_misbehave(tck)

		// Tick the recent transactions counter
		if now.After(c.txsNxt) {
			c.Mutex.Lock()
			if c.txsCurIdx == len(c.txsCha)-1 {
				c.txsCurIdx = 0
			} else {
				c.txsCurIdx++
			}
			c.X.TxsReceived -= int(c.txsCha[c.txsCurIdx])
			c.txsCha[c.txsCurIdx] = 0
			c.txsNxt = c.txsNxt.Add(TxsCounterTick)
			c.Mutex.Unlock()
		}

		if mfpb := common.MinFeePerKB(); mfpb != c.X.LastMinFeePerKByte {
			c.X.LastMinFeePerKByte = mfpb
			if c.Node.Version >= 70013 {
				c.SendFeeFilter()
			}
		}

		if now.After(c.nextMaintanence) {
			c.ExpireHeadersAndGetData(&now, 0)
			c.nextMaintanence = now.Add(MAINTANENCE_PERIOD)
		}

		// Ask node for new addresses...?
		if !c.X.OurGetAddrDone && peersdb.NeedMorePeers() {
			common.CountSafe("AddrsWanted")
			c.SendRawMsg("getaddr", nil, false)
			c.X.OurGetAddrDone = true
		}
	}

	c.Mutex.Lock()
	if c.HasNetworkService() && !c.X.GetHeadersInProgress && !c.X.AllHeadersReceived && len(c.GetBlockInProgress) == 0 {
		c.Mutex.Unlock()
		c.sendGetHeaders()
		return // new headers requested
	}

	drop := c.drop
	bip := len(c.GetBlockInProgress)
	if c.X.AllHeadersReceived {
		if !c.X.GetBlocksDataNow && now.After(c.nextGetData) {
			c.X.GetBlocksDataNow = true
		}
		if c.X.GetBlocksDataNow && !drop && bip <= c.keepBlocksOver {
			c.X.GetBlocksDataNow = false
			c.Mutex.Unlock()
			c.GetBlockData()
			return // block data requested
		}
	}
	c.Mutex.Unlock()

	if drop && bip == 0 {
		//fmt.Println(c.ConnID, "- dropping")
		c.Disconnect(true, "PeerDropped")
		return
	}

	if new_sec { // nothing requested - free to ping..
		c.TryPing(now)
	}
}

func DoNetwork(ad *peersdb.PeerAddr) {
	conn := NewConnection(ad)
	Mutex_net.Lock()
	if _, ok := OpenCons[ad.UniqID()]; ok {
		common.CountSafe("ConnectingAgain")
		Mutex_net.Unlock()
		return
	}
	if ad.Friend || ad.Manual {
		conn.MutexSetBool(&conn.X.IsSpecial, true)
	}
	conn.addToList()
	OutConsActive++
	Mutex_net.Unlock()
	go func() {
		type dialResult struct {
			con net.Conn
			e   error
		}
		con_done := make(chan dialResult, 1)

		go func(addr string) {
			// we do net.Dial() in paralell routine, so we can abort quickly upon request
			c, e := net.DialTimeout("tcp4", addr, TCPDialTimeout)
			con_done <- dialResult{c, e}
		}(fmt.Sprintf("%d.%d.%d.%d:%d", ad.Ip4[0], ad.Ip4[1], ad.Ip4[2], ad.Ip4[3], ad.Port))

		for {
			select {
			case r := <-con_done:
				if r.e == nil {
					Mutex_net.Lock()
					conn.Conn = r.con
					conn.X.ConnectedAt = time.Now()
					Mutex_net.Unlock()
					conn.Run()
				} else {
					conn.Mutex.Lock()
					conn.dead = true
					conn.Mutex.Unlock()
				}
			case <-time.After(10 * time.Millisecond):
				if !conn.IsBroken() {
					continue
				}
				// aborted while still dialing - close the socket if the dial succeeds later
				go func() {
					if r := <-con_done; r.con != nil {
						r.con.Close()
					}
				}()
			}
			break
		}

		Mutex_net.Lock()
		conn.delFromList()
		OutConsActive--
		Mutex_net.Unlock()

		conn.Mutex.Lock()
		dead := conn.dead
		conn.Mutex.Unlock()
		if dead {
			ad.Dead(networkOk())
		} else {
			ad.Disconnected()
		}
	}()
}

func tcpServerRunning() (yes bool) {
	Mutex_net.Lock()
	yes = TCPServerStarted
	Mutex_net.Unlock()
	return
}

// startTCPServer starts the TCP server, unless it is already running or has just failed.
func startTCPServer(now time.Time) {
	Mutex_net.Lock()
	defer Mutex_net.Unlock()
	if !TCPServerStarted && now.After(next_tcp_server) {
		TCPServerStarted = true
		go tcp_server()
	}
}

// TCP server
func tcp_server() {
	var ad net.TCPAddr
	ad.IP = net.ParseIP(common.CFG.Net.BindToIF)
	if ad.IP == nil {
		fmt.Println("Check config value of Net.BindToIF - binding to any...")
		ad.IP = net.IPv4(0, 0, 0, 0)
	}
	ad.Port = int(common.ConfiguredTcpPort())

	lis, e := net.ListenTCP("tcp4", &ad)
	if e != nil {
		fmt.Println("ListenTCP", e.Error())
		// Leaving TCPServerStarted set would make NetCloseAll() wait forever
		Mutex_net.Lock()
		TCPServerStarted = false
		next_tcp_server = time.Now().Add(tcpServerRetryPeriod)
		Mutex_net.Unlock()
		return
	}
	defer lis.Close()

	//fmt.Println("TCP server started at", ad.String())

	for common.IsListenTCP() {
		//common.CountSafe("NetServerLoops")
		Mutex_net.Lock()
		ica := InConsActive
		Mutex_net.Unlock()
		if ica < common.Get(&common.CFG.Net.MaxInCons) {
			lis.SetDeadline(time.Now().Add(100 * time.Millisecond))
			tc, e := lis.AcceptTCP()
			if e != nil {
				if ne, ok := e.(net.Error); !ok || !ne.Timeout() {
					common.CountSafe("NetAcceptError") // e.g. too many open files
					time.Sleep(100 * time.Millisecond)
				}
			} else if !common.IsListenTCP() {
				tc.Close()
			} else {
				var terminate bool

				// set port to default, for incomming connections
				ad, e := peersdb.NewIncommingConnection(tc.RemoteAddr().String(), true)
				if e == nil {
					//fmt.Println("incomming connection from", ad.Ip(), tc.RemoteAddr().String())
					// Hammering protection
					HammeringMutex.Lock()
					if rd := RecentlyDisconnected[ad.NetAddr.Ip4]; rd != nil {
						rd.Count++
						terminate = rd.Count > HammeringMaxAllowedCount
					}
					HammeringMutex.Unlock()

					if terminate {
						common.CountSafe("BanHammerIn")
						ad.Ban("HammerIn")
					} else {
						// Incoming IP passed all the initial checks - talk to it
						conn := NewConnection(ad)
						conn.X.ConnectedAt = time.Now()
						conn.X.Incomming = true
						conn.Conn = tc
						Mutex_net.Lock()
						if _, ok := OpenCons[ad.UniqID()]; ok {
							//fmt.Println(ad.Ip(), "already connected")
							common.CountSafe("SameIpReconnect")
							Mutex_net.Unlock()
							terminate = true
						} else {
							conn.addToList()
							InConsActive++
							Mutex_net.Unlock()
							go func() {
								conn.Run()
								Mutex_net.Lock()
								conn.delFromList()
								InConsActive--
								Mutex_net.Unlock()
							}()
						}
					}
				} else {
					common.CountSafe("InConnDenied")
					terminate = true
				}

				// had any error occurred - close the TCP connection
				if terminate {
					tc.Close()
				}
			}
		} else {
			time.Sleep(1e8)
		}
	}
	Mutex_net.Lock()
	for _, c := range OpenCons {
		if c.X.Incomming {
			c.Disconnect(false, "CloseAllIn")
		}
	}
	TCPServerStarted = false
	Mutex_net.Unlock()
	//fmt.Println("TCP server stopped")
}

var friends_pubkey_cache map[string][]byte

func ConnectFriends() {
	common.CountSafe("ConnectFriends")

	f, _ := os.Open(common.GocoinHomeDir + "friends.txt")
	if f == nil {
		return
	}
	defer f.Close()

	var auth_pubkeys [][]byte
	var special_agents []string
	var special_ips [][4]byte
	var addrs_to_connect []*peersdb.PeerAddr
	friend_ids := make(map[uint64]bool)

	new_pubkey_cache := make(map[string][]byte)
	rd := bufio.NewReader(f)
	if rd != nil {
		for {
			ln, _, er := rd.ReadLine()
			if er != nil {
				break
			}
			lns := strings.Trim(string(ln), " \r\n\t")
			if len(lns) == 0 || lns[0] == '#' {
				continue
			}
			ls := strings.SplitN(lns, " ", 2)
			if len(ls[0]) > 1 {
				var done bool
				switch ls[0][0] {
				case '@':
					var pk []byte
					pks := ls[0][1:]
					if friends_pubkey_cache != nil {
						pk = friends_pubkey_cache[pks]
						//fmt.Println(" - from cache:", len(pk))
					}
					if pk == nil {
						pk = btc.Decodeb58(pks)
					}
					if len(pk) == 33 {
						new_pubkey_cache[pks] = pk
						auth_pubkeys = append(auth_pubkeys, pk)
						//fmt.Println("Using Auth Key:", hex.EncodeToString(pk))
					} else {
						fmt.Println(pks, "is not a valid Auth Key. Check your friends.txt file")
					}

				case '+':
					if ad, _ := peersdb.NewAddrFromString(ls[0][1:], false); ad != nil {
						special_ips = append(special_ips, ad.Ip4)
					}

				case '*':
					special_agents = append(special_agents, ls[0][1:])

				}
				if done {
					continue
				}
			}
			if peersdb.ConnectOnly != "" {
				// Do not connect to friends in single connection mode
				continue
			}
			ad, _ := peersdb.NewAddrFromString(ls[0], false)
			if ad != nil {
				//fmt.Println(" Trying to connect", ad.Ip())
				addrs_to_connect = append(addrs_to_connect, ad)
				continue
			}
		}
	}
	if len(new_pubkey_cache) > 0 {
		friends_pubkey_cache = new_pubkey_cache
	} else {
		friends_pubkey_cache = nil
	}
	FriendsAccess.Lock()
	AuthPubkeys = auth_pubkeys
	SpecialAgents = special_agents
	SpecialIPs = special_ips
	FriendsAccess.Unlock()

	for _, ad := range addrs_to_connect {
		Mutex_net.Lock()
		curr := OpenCons[ad.UniqID()]
		Mutex_net.Unlock()
		if curr == nil {
			ad.Friend = true
			DoNetwork(ad)
		} else {
			curr.Mutex.Lock()
			curr.PeerAddr.Friend = true
			curr.X.IsSpecial = true
			curr.Mutex.Unlock()
		}
		friend_ids[ad.UniqID()] = true
	}

	// Unmark those that are not longer friends
	Mutex_net.Lock()
	for _, v := range OpenCons {
		v.Lock()
		if v.PeerAddr.Friend && !friend_ids[v.PeerAddr.UniqID()] {
			v.PeerAddr.Friend = false
			if !v.PeerAddr.Manual {
				v.X.IsSpecial = false
			}
		}
		v.Unlock()
	}
	Mutex_net.Unlock()
}

// giveUpOnBlocks checks the blocks from BlocksToGetFailed: unpins those that their announcers are
// not serving and drops the ones that nobody has served for too long.
func giveUpOnBlocks(now time.Time, valid_peer_ids ...uint64) {
	MutexRcv.Lock()
	if len(BlocksToGetFailed) > 0 && now.After(BlocksToGetFailedCheck) {
		new_BlocksToGetFailed := make(map[btc.BIDX]struct{})
		for idx := range BlocksToGetFailed {
			v, ok := BlocksToGet[idx]
			if !ok {
				continue // we are not interested in this block anymore
			}
			age := time.Since(v.Started)

			if age >= GiveUpOnBlockAfter {
				// Nobody has served us this block for a very long time, so stop asking.
				// Note: we have not verified it, so do not mark it as invalid. If any
				// peer announces its header again, we will fetch it again - and we will
				// not ban anybody for announcing it.
				common.CountSafe("BlockDlGivenUp")
				/*fmt.Println(time.Now().Format("15:04:05"), "Give up on block", v.Height,
				v.BlockHash.String(), "announced", age.String(), "ago, while @",
				common.Last.BlockHeight())*/
				DelB2G(idx)
				DiscardBlock(v.BlockTreeNode, false)
				continue
			}

			if len(v.OnlyFetchFrom) != 0 {
				var still_hope bool
				for _, pid := range v.OnlyFetchFrom {
					if slices.Contains(valid_peer_ids, pid) {
						still_hope = true
						break
					}
				}
				if !still_hope || age >= UnpinBlockAfter {
					// Either none of the peers that announced this block is connected
					// anymore, or they are taking too long. Never discard a block just
					// because of that - let any peer serve it to us instead.
					common.CountSafe("BlockDlUnpinned")
					v.OnlyFetchFrom = nil
				}
			}

			// Keep watching it, so we can eventually give up on it, if it never arrives.
			new_BlocksToGetFailed[idx] = struct{}{}
		}
		BlocksToGetFailed = new_BlocksToGetFailed
		if len(BlocksToGetFailed) > 0 {
			BlocksToGetFailedCheck = now.Add(time.Minute) // some were not old enough yet. check them again in a minute
		}
	}
	MutexRcv.Unlock()
}

func NetworkTick() {
	now := time.Now()

	if common.IsListenTCP() {
		startTCPServer(now)
	}

	// Push GetHeaders if not in progress
	Mutex_net.Lock()
	var cnt_headers_in_progress int
	var max_headers_got_cnt int
	var _v *OneConnection
	valid_peer_ids := make([]uint64, 0, len(OpenCons))
	for _, v := range OpenCons {
		v.Mutex.Lock()
		valid_peer_ids = append(valid_peer_ids, v.PeerAddr.UniqID())
		if !v.X.AllHeadersReceived || v.X.GetHeadersInProgress {
			cnt_headers_in_progress++
		} else if !v.X.LastHeadersEmpty {
			if _v == nil || v.X.TotalNewHeadersCount > max_headers_got_cnt {
				max_headers_got_cnt = v.X.TotalNewHeadersCount
				_v = v
			}
		}
		v.Mutex.Unlock()
	}
	conn_cnt := OutConsActive
	Mutex_net.Unlock()

	giveUpOnBlocks(now, valid_peer_ids...)

	if cnt_headers_in_progress == 0 {
		if _v != nil {
			common.CountSafe("GetHeadersPush")
			/*fmt.Println("No headers_in_progress, so take it from", _v.ConnID,
			_v.X.TotalNewHeadersCount, _v.X.LastHeadersEmpty)*/
			_v.Mutex.Lock()
			if _v.X.Debug {
				fmt.Println(_v.ConnID, "- GetHeadersPush")
			}
			_v.X.AllHeadersReceived = false
			_v.Mutex.Unlock()
		} else {
			common.CountSafe("GetHeadersNone")
		}
	}

	var drop_peer_period time.Duration
	if doingChainSync() {
		drop_peer_period = 2 * time.Minute
	} else {
		drop_peer_period = common.Get(&common.DropSlowestEvery)
	}
	if drop_peer_period != 0 {
		if next_drop_peer.IsZero() {
			next_drop_peer = now.Add(drop_peer_period)
		} else if now.After(next_drop_peer) {
			if drop_worst_peer() {
				next_drop_peer = now.Add(drop_peer_period)
			} else {
				// If no peer dropped this time, try again sooner
				next_drop_peer = now.Add(drop_peer_period >> 2)
			}
		}
	}

	// hammering protection - expire recently disconnected, but not more often than once a minute
	if next_clean_hammers.IsZero() {
		next_clean_hammers = now.Add(HammeringExpirePeriod)
	} else if now.After(next_clean_hammers) {
		HammeringMutex.Lock()
		for k, t := range RecentlyDisconnected {
			if now.Sub(t.Time) >= HammeringMinReconnect {
				delete(RecentlyDisconnected, k)
			}
		}
		HammeringMutex.Unlock()
		next_clean_hammers = now.Add(HammeringExpirePeriod)
	}

	// Connect friends
	Mutex_net.Lock()
	if now.After(NextConnectFriends) {
		Mutex_net.Unlock()
		ConnectFriends()
		Mutex_net.Lock()
		NextConnectFriends = now.Add(15 * time.Minute)
	}
	Mutex_net.Unlock()

	if max_cnt := common.Get(&common.CFG.Net.MaxOutCons); conn_cnt < max_cnt {
		required_mask := uint64(btc.SERVICE_SEGWIT)
		if doingChainSync() {
			required_mask |= btc.SERVICE_NETWORK // for IBD, only take nodes that serve all blocks
		}
		if ad := choosePeerToConnect(now, required_mask, conn_cnt, max_cnt); ad != nil {
			DoNetwork(ad)
		} else if conn_cnt == 0 {
			peersdb.RetrySeeds(now)
		}
	}
	txRequestsTick(now)
	txpool.Tick()
}

func (c *OneConnection) SendFeeFilter() {
	var pl [8]byte
	binary.LittleEndian.PutUint64(pl[:], c.X.LastMinFeePerKByte)
	c.SendRawMsg("feefilter", pl[:], false)
}

// getMPTicketMutex makes taking/releasing of txpool.GetMPInProgressTicket atomic
// with updating GetMPInProgressConnID, so the ticket's owner is always known.
// GetMPInProgressConnID is zero when nobody holds the ticket (ConnIDs start from 1).
var getMPTicketMutex sync.Mutex

// takeGetMPTicket returns true if the ticket has been acquired for this connection.
func (c *OneConnection) takeGetMPTicket() (ok bool) {
	getMPTicketMutex.Lock()
	select {
	case txpool.GetMPInProgressTicket <- true:
		GetMPInProgressConnID.Store(int(c.ConnID))
		ok = true
	default:
	}
	getMPTicketMutex.Unlock()
	return
}

// holdsGetMPTicket returns the ID of the ticket's holder (zero if none) and whether it is us.
func (c *OneConnection) holdsGetMPTicket() (holder int, ours bool) {
	getMPTicketMutex.Lock()
	if len(txpool.GetMPInProgressTicket) != 0 {
		holder = GetMPInProgressConnID.Get()
		ours = holder == int(c.ConnID)
	}
	getMPTicketMutex.Unlock()
	return
}

// releaseGetMPTicket gives the ticket back, but only if it is held by this connection.
// It never blocks.
func (c *OneConnection) releaseGetMPTicket() {
	getMPTicketMutex.Lock()
	if GetMPInProgressConnID.Get() == int(c.ConnID) {
		GetMPInProgressConnID.Store(0)
		select {
		case <-txpool.GetMPInProgressTicket:
		default:
		}
	}
	getMPTicketMutex.Unlock()
}

// clearGetMPRequest removes the pending request from c.GetMP (never blocks).
func (c *OneConnection) clearGetMPRequest() {
	select {
	case <-c.GetMP:
	default:
	}
}

// GetMPDone should be called upon receiving "getmpdone" message or when the peer disconnects.
func (c *OneConnection) GetMPDone(pl []byte) {
	if len(c.GetMP) == 0 {
		return
	}

	holder, ours := c.holdsGetMPTicket()
	if holder == 0 {
		// This will happen when our chain is not yet synchronized and we are disconnecting a peer which have sent "authack"
		return
	}

	if !ours {
		if len(pl) < 1 {
			c.clearGetMPRequest()
		} else {
			fmt.Println("PEER", c.ConnID, "MISBEHAVE: Sent getmpdone but ticket", holder, "held elsewere")
		}
		return
	}

	// the ticket is ours
	if len(pl) >= 1 && pl[0] != 0 && c.SendGetMP() == nil {
		return // "getmp" sent again - keep the ticket
	}
	c.clearGetMPRequest()
	c.releaseGetMPTicket()
}

// peerAlive updates the peer's record in the database, after receiving a message from it.
func (c *OneConnection) peerAlive() {
	if c.X.Incomming {
		c.PeerAddr.AliveIncoming()
	} else {
		c.PeerAddr.Alive()
	}
}

// Run starts a process that handles communication with a single peer.
func (c *OneConnection) Run() {
	// Always clean up, no matter how we leave this function. Note that this one
	// is executed after the function below (the one that recovers from a panic).
	defer c.runCleanup()

	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				err = fmt.Errorf("pkg: %v", r)
			}
			fmt.Println()
			fmt.Println()
			fmt.Println("********************** THIS SHOULD NOT HAPPEN **********************")
			fmt.Println("Please report by sending email to piotr@gocoin.pl")
			fmt.Println("or by logging new issue at https://github.com/piotrnar/gocoin/issues")
			fmt.Println()
			fmt.Println("Make sure to include the data below:")
			fmt.Println()
			fmt.Println(err.Error())
			fmt.Println(string(debug.Stack()))
			fmt.Println()
			fmt.Println("The node will likely malfunction now - it is advised to restart it.")
			fmt.Println("************************ END OF REPORT ****************************")
			c.Disconnect(false, "Panic") // so the writing thread exits too
		}
	}()

	if !c.X.Incomming {
		c.SendVersion()
		common.CountSafe("NetConnOut")
	} else {
		common.CountSafe("NetConnIn")
	}

	c.Mutex.Lock()
	now := time.Now()
	c.X.LastDataGot = now
	c.nextMaintanence = now.Add(MAINTANENCE_PERIOD)
	c.LastPingSent = now.Add(5*time.Second - common.Get(&common.PingPeerEvery)) // do first ping ~5 seconds from now

	c.txsNxt = now.Add(TxsCounterTick)

	c.Mutex.Unlock()

	next_tick := now
	next_invs := now

	c.writing_thread_done.Add(1)
	go c.writing_thread()

	for !c.IsBroken() {
		cmd, read_tried := c.FetchMessage()

		now = time.Now()
		if c.X.VersionReceived && (c.sendInvsNow.Get() || now.After(next_invs)) {
			c.SendInvs()
			next_invs = now.Add(InvsFlushPeriod)
		}

		if now.After(next_tick) {
			if c.Tick(now); c.IsBroken() {
				break
			}
			next_tick = now.Add(PeerTickPeriod)
		}

		if cmd == nil {
			if c.unfinished_getdata != nil && !c.SendingPaused() {
				common.CountSafe("GetDataRestored")
				tmp := c.unfinished_getdata.Bytes()
				//fmt.Println(c.ConnID, "restoring getdata for", len(tmp)/36, "invs")
				c.unfinished_getdata = nil
				c.processGetData(bytes.NewReader(tmp))
			}

			if !read_tried {
				// it will end up here if we did not even try to read anything because of BW limit
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}

		if c.X.VersionReceived {
			c.peerAlive()
		}

		if cmd.cmd == "version" {
			if c.X.VersionReceived {
				//fmt.Println("VersionAgain from", c.ConnID, c.PeerAddr.Ip(), c.Node.Agent)
				c.Misbehave("VersionAgain", 1000/10)
				continue
			}
			if c.X.Incomming {
				//fmt.Println(c.PeerAddr.Ip(), "sending our own version...")
				c.SendVersion()
			}
			er := c.HandleVersion(cmd.pl)
			if er != nil {
				//fmt.Println("version msg error:", er.Error())
				c.DoS("Ver" + er.Error())
				break
			}
			if doingChainSync() {
				if (c.Node.Services & btc.SERVICE_NETWORK) == 0 {
					// during IBD, we disconnect nodes that do not serve all blocks
					common.CountSafe("PeerDropNoBlocks")
					c.Disconnect(false, "NoBlocks")
					break
				}
			}

			c.X.LastMinFeePerKByte = common.MinFeePerKB()

			if c.X.IsGocoin {
				c.SendAuth()
			}

			if c.Node.Version >= 70012 && c.HasNetworkService() {
				c.SendRawMsg("sendheaders", nil, false)
				if c.Node.Version >= 70013 {
					if c.X.LastMinFeePerKByte != 0 {
						c.SendFeeFilter()
					}
					if c.Node.Version >= 70014 && common.Get(&common.CFG.TXPool.Enabled) {
						// ask for compact blocks version 2 only
						c.SendRawMsg("sendcmpct", []byte{0x01, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, false)
					}
				}
			}
			c.PeerAddr.Services = c.Node.Services
			c.PeerAddr.NodeAgent = c.Node.Agent
			c.peerAlive()

			if common.IsListenTCP() {
				c.SendOwnAddr()
			}
			continue
		} else if !c.X.VersionReceived {
			//fmt.Println(c.PeerAddr.Ip(), "version not received but", cmd.cmd)
			c.Misbehave("NoVer"+cmd.cmd, 1000/10)
			continue
		}

		switch cmd.cmd {
		case "inv":
			c.ProcessInv(cmd.pl)

		case "tx":
			if common.AcceptTx() {
				c.ParseTxNet(cmd)
			}

		case "addr":
			c.ParseAddr(cmd.pl)

		case "block": //block received
			c.netBlockReceived(cmd)
			c.MutexSetBool(&c.X.GetBlocksDataNow, true) // ask for more blocks during next tick
			next_tick = now                             // ... and do not wait for it

		case "getblocks":
			c.GetBlocks(cmd.pl)

		case "getdata":
			c.ProcessGetData(cmd.pl)

		case "getaddr":
			if !c.X.GetAddrDone {
				c.HandleGetaddr()
				c.X.GetAddrDone = true
			} else {
				c.Mutex.Lock()
				c.cntInc("SecondGetAddr")
				c.Mutex.Unlock()
				if c.Misbehave("SecondGetAddr", 1000/20) {
					break
				}
			}

		case "ping":
			re := make([]byte, len(cmd.pl))
			copy(re, cmd.pl)
			c.SendRawMsg("pong", re, false)

		case "pong":
			// nil (empty payload) would be taken for a timeout, letting the peer report a fake ping time
			if len(cmd.pl) > 0 {
				c.HandlePong(cmd.pl)
			}

		case "getheaders":
			c.GetHeaders(cmd.pl)

		case "notfound":
			common.CountSafe("NotFound")
			c.txRequestsNotFound(cmd.pl)

		case "headers":
			if c.HandleHeaders(cmd.pl) > 0 {
				c.sendGetHeaders()
			}

		case "wtxidrelay":
			c.wtxidRelayRcvd()

		case "verack":
			c.verackRcvd()

		case "sendheaders":
			c.Mutex.Lock()
			c.Node.SendHeaders = true
			c.Mutex.Unlock()

		case "feefilter":
			if len(cmd.pl) >= 8 {
				c.Mutex.Lock()
				c.X.MinFeeSPKB = int64(binary.LittleEndian.Uint64(cmd.pl[:8]))
				c.Mutex.Unlock()
				//fmt.Println(c.PeerAddr.Ip(), c.Node.Agent, "feefilter", c.X.MinFeeSPKB)
			}

		case "sendcmpct":
			if len(cmd.pl) >= 9 {
				version := binary.LittleEndian.Uint64(cmd.pl[1:9])
				c.Mutex.Lock()
				if version != 1 && version != 2 {
					// BIP152 says to ignore them. Do not put the version in the counter's name, as it may be anything.
					c.cntInc("SendCmpctUnkn")
				} else if version > c.Node.SendCmpctVer {
					//fmt.Println(c.ConnID, "sendcmpct", cmd.pl[0])
					c.Node.SendCmpctVer = version
					c.Node.HighBandwidth = cmd.pl[0] == 1
				} else {
					c.cntInc(fmt.Sprint("SendCmpctV", version))
				}
				c.Mutex.Unlock()
			} else {
				common.CountSafe("SendCmpctErr")
				if len(cmd.pl) != 5 {
					fmt.Println(c.ConnID, c.PeerAddr.Ip(), c.Node.Agent, "sendcmpct", hexHead(cmd.pl))
				}
			}

		case "cmpctblock":
			if !doingChainSync() {
				c.ProcessCmpctBlock(cmd)
			}

		case "getblocktxn":
			c.ProcessGetBlockTxn(cmd.pl)
			//fmt.Println(c.ConnID, c.PeerAddr.Ip(), c.Node.Agent, "getblocktxn", hex.EncodeToString(cmd.pl))

		case "blocktxn":
			c.ProcessBlockTxn(cmd)
			//fmt.Println(c.ConnID, c.PeerAddr.Ip(), c.Node.Agent, "blocktxn", hex.EncodeToString(cmd.pl))

		case "getmp":
			if c.X.Authorized {
				c.ProcessGetMP(cmd.pl)
			}

		case "getpeers":
			if c.X.Authorized {
				c.SendPeers()
			}

		case "peers":
			if cmd.trusted {
				c.ParsePeers(cmd.pl)
			}

		case "xauth": // "xauth" supports encryption and makes "auth" deprecated as not secure
			c.AuthRvcd(cmd.pl)

		case "authack":
			c.AuthAckRcvd(cmd)

		case "getmpdone":
			c.GetMPDone(cmd.pl)

		case "filterload", "filteradd", "filterclear", "merkleblock":
			c.DoS("SPV")

		default:
		}
	}
}

// runCleanup releases everything that Run() was holding, after the connection is over.
func (c *OneConnection) runCleanup() {
	c.GetMPDone(nil)       // release the ticket, if kept
	c.releaseGetMPTicket() // ... and make sure it is released, whatever the state

	c.Conn.SetWriteDeadline(time.Now()) // this should cause c.Conn.Write() to terminate
	select {
	case c.writing_thread_push <- true: // wake up the writing thread, if it is waiting for data
	default:
	}
	c.writing_thread_done.Wait()

	// never lock MutexRcv within c.Mutex (see ExpireHeadersAndGetData)
	MutexRcv.Lock()
	c.Mutex.Lock()
	for k := range c.GetBlockInProgress {
		blockDlAborted(k)
	}
	ban := c.banit
	c.Mutex.Unlock()
	MutexRcv.Unlock()

	if c.PeerAddr.Friend || c.X.Authorized {
		common.CountSafePar("FDisconnect-", ban)
	} else {
		if ban {
			c.PeerAddr.Ban(c.ban_reason)
			common.CountSafe("PeersBanned")
		} else if c.X.Incomming && !c.MutexGetBool(&c.X.Authorized) {
			var rd *RecentlyDisconnectedType
			HammeringMutex.Lock()
			rd = RecentlyDisconnected[c.PeerAddr.NetAddr.Ip4]
			if rd == nil {
				rd = &RecentlyDisconnectedType{Time: time.Now(), Count: 1}
			}
			rd.Why = c.why_disconnected
			RecentlyDisconnected[c.PeerAddr.NetAddr.Ip4] = rd
			HammeringMutex.Unlock()
		}
	}
	c.Conn.Close()
}
