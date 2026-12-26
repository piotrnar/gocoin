package network

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/qdb"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

// MaxExternalIps is how many different IPs, reported to us by the peers as ours, we keep.
const MaxExternalIps = 32

var (
	ExternalIp4            map[uint32][2]uint = make(map[uint32][2]uint) // [0]-count, [1]-timestamp
	ExternalIpMutex        sync.Mutex
	ExternalIpExpireTicker int
)

func ExternalAddrLen() (res int) {
	ExternalIpMutex.Lock()
	res = len(ExternalIp4)
	ExternalIpMutex.Unlock()
	return
}

type ExternalIpRec struct {
	IP  uint32
	Cnt uint
	Tim uint
}

// GetExternalIPs returns the list sorted by "freshness".
func GetExternalIPs() (arr []ExternalIpRec) {
	ExternalIpMutex.Lock()
	defer ExternalIpMutex.Unlock()

	arr = make([]ExternalIpRec, 0, len(ExternalIp4)+1)
	var arx *ExternalIpRec

	if external_ip := common.GetExternalIp(); external_ip != "" {
		var a, b, c, d int
		if n, _ := fmt.Sscanf(external_ip, "%d.%d.%d.%d", &a, &b, &c, &d); n == 4 && (uint(a|b|c|d)&0xffffff00) == 0 {
			arx = new(ExternalIpRec)
			arx.IP = (uint32(a) << 24) | (uint32(b) << 16) | (uint32(c) << 8) | uint32(d)
			arx.Cnt = 1e6
			arx.Tim = uint(time.Now().Unix()) + 60
			arr = append(arr, *arx)
		}
	}

	if len(ExternalIp4) > 0 {
		for ip, rec := range ExternalIp4 {
			if arx != nil && arx.IP == ip {
				continue
			}
			arr = append(arr, ExternalIpRec{IP: ip, Cnt: rec[0], Tim: rec[1]})
		}

		if len(arr) > 1 {
			sort.Slice(arr, func(i, j int) bool {
				if arr[i].Cnt > 3 && arr[j].Cnt > 3 || arr[i].Cnt == arr[j].Cnt {
					return arr[i].Tim > arr[j].Tim
				}
				return arr[i].Cnt > arr[j].Cnt
			})
		}
	}

	return
}

func BestExternalAddr() []byte {
	arr := GetExternalIPs()

	// Expire any extra IP if it has been stale for more than an hour
	if len(arr) > 1 {
		worst := &arr[len(arr)-1]

		if uint(time.Now().Unix())-worst.Tim > 3600 {
			common.CountSafe("ExternalIPExpire")
			ExternalIpMutex.Lock()
			if ExternalIp4[worst.IP][0] == worst.Cnt {
				delete(ExternalIp4, worst.IP)
			}
			ExternalIpMutex.Unlock()
		}
	}

	res := make([]byte, 26)
	binary.LittleEndian.PutUint64(res[0:8], common.Services)
	// leave ip6 filled with zeros, except for the last 2 bytes:
	res[18], res[19] = 0xff, 0xff
	if len(arr) > 0 {
		binary.BigEndian.PutUint32(res[20:24], arr[0].IP)
	}
	binary.BigEndian.PutUint16(res[24:26], common.ConfiguredTcpPort())
	return res
}

// HandleGetaddr sends the response to "getaddr" message.
// Sends addr message with up to 500 randomly selected peers from our database.
// Selects only peers that we have been seeing alive and have not been banned.
func (c *OneConnection) HandleGetaddr() {
	pers := peersdb.GetRecentPeers(MaxAddrsPerMessage, false, func(p *peersdb.PeerAddr) bool {
		return p.Banned != 0 || !p.SeenAlive // we only return addresses that we've seen alive
	})
	if len(pers) > 0 {
		buf := new(bytes.Buffer)
		btc.WriteVlen(buf, uint64(len(pers)))
		for i := range pers {
			binary.Write(buf, binary.LittleEndian, pers[i].Time)
			buf.Write(pers[i].NetAddr.Bytes())
		}
		c.SendRawMsg("addr", buf.Bytes(), false)
	}
}

func (c *OneConnection) SendOwnAddr() {
	if ExternalAddrLen() > 0 {
		buf := new(bytes.Buffer)
		btc.WriteVlen(buf, uint64(1))
		binary.Write(buf, binary.LittleEndian, uint32(time.Now().Unix()))
		buf.Write(BestExternalAddr())
		c.SendRawMsg("addr", buf.Bytes(), false)
	}
}

const (
	peerUpdated  = iota // we already had it
	peerAdded           // new record
	peerRejected        // new, but there is no more space in the DB
)

// storeReceivedPeer puts an address that we got from this peer into the database.
func (c *OneConnection) storeReceivedPeer(a *peersdb.PeerAddr) int {
	k := qdb.KeyType(a.UniqID())
	peersdb.Lock()
	defer peersdb.Unlock()
	if v := peersdb.PeerDB.Get(k); v != nil {
		op := peersdb.NewPeer(v)
		if !op.SeenAlive && a.Time > op.Time {
			op.Time = a.Time // only update the time if peer not seen alive (yet)
		}
		peersdb.PeerDB.Put(k, op.Bytes())
		return peerUpdated
	}
	if peersdb.PeerDB.Count() >= peersdb.MaxPeersInDB+peersdb.MaxPeersDeviation {
		return peerRejected
	}
	a.CameFromIP = c.PeerAddr.Ip4[:]
	peersdb.PeerDB.Put(k, a.Bytes())
	return peerAdded
}

// SendPeers sends "peers" message, which is the response to "getpeers" from an authorized peer.
// It has the same format as "addr", but carries all the peers that we know to be alive (up to
// MaxSharedPeers of the most recently seen ones).
func (c *OneConnection) SendPeers() {
	if peersdb.ConnectOnly != "" {
		return // we do not use our database in this mode
	}
	seen_after := uint32(time.Now().Add(-peersdb.ExpireAlivePeerAfter).Unix())
	pers := peersdb.GetRecentPeers(MaxSharedPeers, true, func(p *peersdb.PeerAddr) bool {
		return !p.SeenAlive || p.Banned != 0 || p.FailCount != 0 || p.Time < seen_after ||
			p.Ip4 == c.PeerAddr.Ip4 // the peer does not need its own address
	})
	if len(pers) == 0 {
		return
	}
	buf := new(bytes.Buffer)
	btc.WriteVlen(buf, uint64(len(pers)))
	for _, p := range pers {
		binary.Write(buf, binary.LittleEndian, p.Time)
		buf.Write(p.NetAddr.Bytes())
	}
	c.SendRawMsg("peers", buf.Bytes(), true)
}

// ParsePeers parses "peers" message. Only call it if the message came from an authorized peer.
// The new records are not marked as SeenAlive, because we have not connected to them yet.
// The most recently seen ones will be tried first (see peersdb.GetPeersToTry).
func (c *OneConnection) ParsePeers(pl []byte) {
	b := bytes.NewBuffer(pl)
	cnt, er := btc.ReadVLen(b)
	if er != nil || cnt > MaxSharedPeers || uint64(b.Len()) != 30*cnt {
		c.DoS("PeersError")
		return
	}
	var stats [3]uint64
	var invalid uint64
	now := uint32(time.Now().Unix())
	for ; cnt > 0; cnt-- {
		a := peersdb.NewPeer(b.Next(30))
		if !peersdb.IsV4Mapped(a.Ip6[:]) || !sys.ValidIp4(a.Ip4[:]) || a.Port == 0 ||
			(a.Services&btc.SERVICE_SEGWIT) == 0 {
			invalid++
			continue
		}
		a.Time = min(a.Time, now)
		stats[c.storeReceivedPeer(a)]++
	}
	common.CountSafeAdd("PeersGotOld", stats[peerUpdated])
	common.CountSafeAdd("PeersGotNew", stats[peerAdded])
	common.CountSafeAdd("PeersGotNoSpace", stats[peerRejected])
	common.CountSafeAdd("PeersGotInvalid", invalid)
}

// ParseAddr parses the network's "addr" message.
func (c *OneConnection) ParseAddr(pl []byte) {
	var c_ip6, c_ip_invalid, c_future, c_old, c_new_rejected, c_new_taken, c_stale, c_no_segwit uint64
	have_enough := !peersdb.NeedMorePeers()
	b := bytes.NewBuffer(pl)
	cnt, _ := btc.ReadVLen(b)
	for i := 0; i < int(cnt); i++ {
		var buf [30]byte
		n, e := b.Read(buf[:])
		if n != len(buf) || e != nil {
			common.CountSafe("AddrError")
			c.DoS("AddrError")
			break
		}
		a := peersdb.NewPeer(buf[:])
		if !peersdb.IsV4Mapped(a.Ip6[:]) {
			c_ip6++
		} else if (a.Services & btc.SERVICE_SEGWIT) == 0 {
			c_no_segwit++
		} else if !sys.ValidIp4(a.Ip4[:]) {
			c_ip_invalid++
		} else {
			now := uint32(time.Now().Unix())
			if a.Time > now {
				if a.Time-now >= 3600 { // It more than 1 hour in the future, reject it
					c_future++
					if c.Misbehave("AdrFuture", 50) {
						break
					}
					continue
				}
				a.Time = now
			} else if have_enough && now-a.Time >= 24*3600 {
				c_stale++ // addr older than 24 hour - ignore it, if we have enough in the DB
				continue
			}
			switch c.storeReceivedPeer(a) {
			case peerUpdated:
				c_old++
			case peerAdded:
				c_new_taken++
			case peerRejected:
				c_new_rejected++
			}
		}
	}
	common.CounterMutex.Lock()
	if c_ip6 > 0 {
		common.CountAdd("AddrIPv6", c_ip6)
	}
	if c_ip_invalid > 0 {
		common.CountAdd("AddrIPinvalid", c_ip_invalid)
	}
	if c_future > 0 {
		common.CountAdd("AddrFuture", c_future)
	}
	if c_old > 0 {
		common.CountAdd("AddrUpdated", c_old)
	}
	if c_new_taken > 0 {
		common.CountAdd("AddrNewYES", c_new_taken)
	}
	if c_new_rejected > 0 {
		common.CountAdd("AddrNewNO", c_new_rejected)
	}
	if c_stale > 0 {
		common.CountAdd("AddrStale", c_stale)
	}
	if c_no_segwit > 0 {
		common.CountAdd("AddrNoSegWit", c_no_segwit)
	}
	common.CounterMutex.Unlock()
	c.Mutex.Lock()
	c.X.AddrMsgsRcvd++
	c.X.NewAddrsRcvd += c_new_taken + c_new_rejected
	c.Mutex.Unlock()
	if c.X.NewAddrsRcvd > 100 && c.X.AddrMsgsRcvd >= 10 && time.Since(c.X.ConnectedAt) < 10*time.Second {
		// delete all the new records that came from this ip
		delcnt := peersdb.DeleteFromIP(c.PeerAddr.Ip4[:])
		common.CountSafeAdd("AddrBanUndone", uint64(delcnt))
		//fmt.Println("Address flood from", c.PeerAddr.Ip(), c.Node.Agent, c.X.Incomming, c.X.AddrMsgsRcvd, time.Now().Sub(c.X.ConnectedAt).String(), delcnt)
		c.DoS("AddrFlood")
	}
}
