package peersdb

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/qdb"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

const (
	ExpireDeadPeerAfter   = (1 * 24 * time.Hour)
	ExpireAlivePeerAfter  = (3 * 24 * time.Hour)
	ExpireBannedPeerAfter = (7 * 24 * time.Hour)
	MaxPeersDeviation     = 2500
	ExpirePeersPeriod     = (5 * time.Minute)

	MaxNeverAliveFails = 3                // forget a peer never seen alive, after that many failed attempts
	MaxAliveFails      = 3                // forget a peer not seen for ExpireAlivePeerAfter, after that many failed attempts
	RetryPeerAfter     = 10 * time.Minute // do not try the same peer again sooner than that...
	RetryPeerAfterMax  = 24 * time.Hour   // ... doubling the time with each failure, up to this value
	RetryPeerAnyway    = time.Minute      // use this delay, if there is no other peer to try

	untriedCountPeriod = 15 * time.Second
)

var (
	MinUntriedPeers = int(1000) // we want to have at least that many not banned peers, that we have not connected to yet
	MinAlivePeers   = int(300)  // do not expire peers seen alive (unless they keep failing), if we have less than that
	MaxPeersInDB    = int(70000)
)

/*
Serialized peer record (all values are LSB unless specified otherwise):
 [0:4] - Unix timestamp of when last the peer was seen
 [4:12] - Services
 [12:24] - IPv6 (network order)
 [24:28] - IPv4 (network order)
 [28:30] - TCP port (big endian)
 [30:34] - OPTIONAL:
 	highest bit: set to 1 of peer has been seen "alive"
	low 31 bits: if present, unix timestamp of when the peer was banned divided by 2
 [35] - OPTIONAL flags
    bit(0) - Indicates BanReadon present (byte_len followed by the string)
    bit(1) - Indicates CameFromIP present (for IP4: len byte 4 followed by 4 bytes of IP)
    bit(2) - Agent string from the Version message
    bit(3) - Last attempt: 1 byte with number of failures in a row, 4 bytes with unix timestamp of the last attempt
	bits(4-7) - reserved

  Extra fields are always present int the order defined by the flags (from bit 0 to 7).
  Each extra field is one byte of length followed by the length bytes of data.

*/

var (
	PeerDB       *qdb.DB
	proxyPeer    *PeerAddr // when this is not nil we should only connect to this single node
	peerdb_mutex sync.Mutex

	ConnectOnly string
	Services    uint64 = 1

	// cached result of counting the untried peers (protected by peerdb_mutex)
	untriedCount   int
	untriedCountAt time.Time

	crctab = crc64.MakeTable(crc64.ISO)
)

type PeerAddr struct {
	BanReason  string
	NodeAgent  string
	CameFromIP []byte
	btc.NetAddr
	key_val   uint64
	lastSaved int64  // update the record only once per minute
	Time      uint32 // When seen last time (by us if SeenAlive, otherwise by the network)
	LastTry   uint32 // When our last connection (or an attempt to connect) ended, or zero if never
	FailCount byte   // How many times in a row it has failed
	Banned    uint32 // time when this address baned or zero if never
	SeenAlive bool
	key_set   bool // cached to avid key crc64 re-calculations
	Manual    bool // Manually connected (from UI)
	Friend    bool // Connected from friends.txt

}

func Lock() {
	peerdb_mutex.Lock()
}

func Unlock() {
	peerdb_mutex.Unlock()
}

func read_extra_field(b *bytes.Buffer) []byte {
	le, er := b.ReadByte()
	if er != nil {
		return nil
	}
	dat := make([]byte, int(le))
	_, er = io.ReadFull(b, dat)
	if er != nil {
		return nil
	}
	return dat
}

func write_extra_field(b *bytes.Buffer, dat []byte) {
	le := len(dat)
	if le > 255 {
		le = 255
	}
	b.WriteByte(byte(le))
	b.Write(dat[:le])
}

func NewPeer(v []byte) (p *PeerAddr) {
	p = new(PeerAddr)
	if len(v) < 30 {
		p.Ip6[10], p.Ip6[11] = 0xff, 0xff
		p.Time = uint32(time.Now().Unix())
		return
	}
	p.Time = binary.LittleEndian.Uint32(v[0:4])
	p.Services = binary.LittleEndian.Uint64(v[4:12])
	copy(p.Ip6[:], v[12:24])
	copy(p.Ip4[:], v[24:28])
	p.Port = binary.BigEndian.Uint16(v[28:30])
	if len(v) >= 34 {
		xd := binary.LittleEndian.Uint32(v[30:34])
		p.SeenAlive = (xd & 0x80000000) != 0
		p.Banned = (xd & 0x7fffffff) << 1
		if len(v) >= 35 {
			extra_fields := v[34]
			if extra_fields != 0 {
				buf := bytes.NewBuffer(v[35:])
				for bit := 0; bit < 8; bit++ {
					if (extra_fields & 0x01) != 0 {
						dat := read_extra_field(buf)
						if dat == nil {
							break // error
						}
						switch bit {
						case 0:
							p.BanReason = string(dat)
						case 1:
							p.CameFromIP = dat
						case 2:
							p.NodeAgent = string(dat)
						case 3:
							if len(dat) >= 5 {
								p.FailCount = dat[0]
								p.LastTry = binary.LittleEndian.Uint32(dat[1:5])
							}
						}
					}
					extra_fields >>= 1
					if extra_fields == 0 {
						break
					}
				}
			}
		}
	}
	return
}

func (p *PeerAddr) Bytes() (res []byte) {
	var x_flags byte
	if p.Banned != 0 && p.BanReason != "" {
		x_flags |= 0x01
	}
	if p.CameFromIP != nil {
		x_flags |= 0x02
	}
	if p.NodeAgent != "" {
		x_flags |= 0x04
	}
	if p.LastTry != 0 {
		x_flags |= 0x08
	}
	b := new(bytes.Buffer)
	binary.Write(b, binary.LittleEndian, p.Time)
	binary.Write(b, binary.LittleEndian, p.Services)
	b.Write(p.Ip6[:])
	b.Write(p.Ip4[:])
	binary.Write(b, binary.BigEndian, p.Port)
	if p.SeenAlive || x_flags != 0 {
		xd := p.Banned >> 1
		if p.SeenAlive {
			xd |= 0x80000000
		}
		binary.Write(b, binary.LittleEndian, xd)
	}
	if x_flags != 0 {
		b.WriteByte(x_flags)
	}
	if (x_flags & 0x01) != 0 {
		write_extra_field(b, []byte(p.BanReason))
	}
	if (x_flags & 0x02) != 0 {
		write_extra_field(b, p.CameFromIP)
	}
	if (x_flags & 0x04) != 0 {
		write_extra_field(b, []byte(p.NodeAgent))
	}
	if (x_flags & 0x08) != 0 {
		var dat [5]byte
		dat[0] = p.FailCount
		binary.LittleEndian.PutUint32(dat[1:5], p.LastTry)
		write_extra_field(b, dat[:])
	}
	res = b.Bytes()
	return
}

func (p *PeerAddr) UniqID() uint64 {
	if !p.key_set {
		h := crc64.New(crctab)
		h.Write(p.Ip6[:]) // since we do not support Ipv6 we could optimize by removing it, but it'd make the DB files backward incompatible
		h.Write(p.Ip4[:])
		h.Write([]byte{byte(p.Port >> 8), byte(p.Port)})
		p.key_set = true
		p.key_val = h.Sum64()
	}
	return p.key_val
}

func NewAddrFromString(ipstr string, force_default_port bool) (p *PeerAddr, e error) {
	port := common.DefaultTcpPort
	x := strings.Index(ipstr, ":")
	if x != -1 {
		if !force_default_port {
			v, er := strconv.ParseUint(ipstr[x+1:], 10, 32)
			if er != nil {
				e = er
				return
			}
			if v > 0xffff {
				e = errors.New("port number too big")
				return
			}
			port = uint16(v)
		}
		ipstr = ipstr[:x] // remove port number
	}
	ipa, er := net.ResolveIPAddr("ip4", ipstr)
	if er == nil {
		if len(ipa.IP) == net.IPv6len {
			ipa.IP = ipa.IP.To4()
		}
		if len(ipa.IP) == net.IPv4len {
			p = NewPeer(nil)
			p.Services = Services
			p.Port = port
			copy(p.Ip4[:], ipa.IP[:])
			if dbp := PeerDB.Get(qdb.KeyType(p.UniqID())); dbp != nil {
				p = NewPeer(dbp) // if we already had it, take the previous record
			}
		} else {
			e = errors.New("peerdb.NewAddrFromString(" + ipstr + ") - address error")
		}
	} else {
		e = errors.New("peerdb.NewAddrFromString(" + ipstr + ") - " + er.Error())
	}
	return
}

func NewIncommingConnection(ipstr string, force_default_port bool) (p *PeerAddr, e error) {
	p, e = NewAddrFromString(ipstr, force_default_port)
	if e != nil {
		return
	}

	if sys.IsIPBlocked(p.Ip4[:]) {
		e = errors.New(ipstr + " is blocked")
		return
	}

	if p.Banned != 0 {
		e = errors.New(p.Ip() + " is banned")
		// If the peer is banned but still trying to connect, update the time so it won't be expiring
		now := time.Now().Unix()
		if now-int64(p.Time) >= 60 { // do not update more often than once per minute
			p.Time = uint32(now)
			p.Save()
		}
		p = nil
	}
	return
}

func DeleteFromIP(ip []byte) int {
	var ks []qdb.KeyType
	peerdb_mutex.Lock()
	PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
		p := NewPeer(v)
		if p.CameFromIP != nil && bytes.Equal(ip, p.CameFromIP) {
			ks = append(ks, k)
		}
		return 0
	})
	for _, k := range ks {
		PeerDB.Del(k)
	}
	peerdb_mutex.Unlock()
	return len(ks)
}

// ExpirePeers removes the peers that are not worth keeping anymore.
func ExpirePeers() {
	peerdb_mutex.Lock()
	defer peerdb_mutex.Unlock()

	now := time.Now()
	expire_dead_before_time := uint32(now.Add(-ExpireDeadPeerAfter).Unix())
	expire_alive_before_time := uint32(now.Add(-ExpireAlivePeerAfter).Unix())
	expire_banned_before_time := uint32(now.Add(-ExpireBannedPeerAfter).Unix())

	var untried, alive ManyPeers
	var todel []qdb.KeyType
	var c_dead1, c_dead2, c_seen_alive, c_banned int

	PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
		rec := NewPeer(v)
		if rec.Banned != 0 {
			// Time gets updated when a banned peer keeps connecting to us
			if rec.Time < expire_alive_before_time && rec.Banned < expire_banned_before_time {
				todel = append(todel, k)
				c_banned++
			}
		} else if rec.SeenAlive {
			alive = append(alive, rec)
		} else {
			untried = append(untried, rec)
		}
		return 0
	})

	sortUntried(untried)
	untried_left := len(untried)
	for i := len(untried) - 1; i >= 0; i-- { // start from the worst ones
		rec := untried[i]
		if PeerDB.Count()-len(todel) > MaxPeersInDB-MaxPeersDeviation {
			c_dead1++ // if DB is full, delete them no matter how old they are
		} else if untried_left <= MinUntriedPeers {
			break
		} else if rec.Time < expire_dead_before_time {
			c_dead2++
		} else {
			continue
		}
		todel = append(todel, qdb.KeyType(rec.UniqID()))
		untried_left--
	}

	sort.Sort(alive)
	alive_left := len(alive)
	for i := len(alive) - 1; i >= 0; i-- { // start from the oldest ones
		rec := alive[i]
		if rec.Time >= expire_alive_before_time {
			break
		}
		// If we have been offline for days, all of them are old, so do not remove
		// the last ones before checking that they really do not respond.
		if alive_left > MinAlivePeers || rec.FailCount >= MaxAliveFails {
			todel = append(todel, qdb.KeyType(rec.UniqID()))
			alive_left--
			c_seen_alive++
		}
	}

	if len(todel) == 0 {
		common.CountSafe("PeersExpireNone")
		return
	}
	for _, k := range todel {
		PeerDB.Del(k)
	}
	untriedCountAt = time.Time{}

	common.CounterMutex.Lock()
	common.CountAdd("PeersExpireNeeded", 1)
	if c_dead1 > 0 {
		common.CountAdd("PeersExpiredDead1", uint64(c_dead1))
	}
	if c_dead2 > 0 {
		common.CountAdd("PeersExpiredDead2", uint64(c_dead2))
	}
	if c_seen_alive > 0 {
		common.CountAdd("PeersExpiredAlive", uint64(c_seen_alive))
	}
	if c_banned > 0 {
		common.CountAdd("PeersExpiredBanned", uint64(c_banned))
	}
	common.CounterMutex.Unlock()
	PeerDB.Defrag(false)
}

// NeedMorePeers returns true if there are not enough peers in the DB, that we could still try.
// Peers that are banned or that we already know, do not count.
func NeedMorePeers() bool {
	peerdb_mutex.Lock()
	defer peerdb_mutex.Unlock()
	if untriedCountAt.IsZero() || time.Since(untriedCountAt) >= untriedCountPeriod {
		untriedCount = 0
		PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
			if p := NewPeer(v); p.Banned == 0 && !p.SeenAlive {
				untriedCount++
			}
			return 0
		})
		untriedCountAt = time.Now()
	}
	return untriedCount < MinUntriedPeers
}

// removeNonIPv4 deletes IPv6 records, which were being added by versions 1.12.0 and 1.12.1.
func removeNonIPv4() int {
	var ks []qdb.KeyType
	peerdb_mutex.Lock()
	PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
		if p := NewPeer(v); !IsV4Mapped(p.Ip6[:]) {
			ks = append(ks, k)
		}
		return 0
	})
	for _, k := range ks {
		PeerDB.Del(k)
	}
	peerdb_mutex.Unlock()
	return len(ks)
}

// IsV4Mapped returns true for an IPv4 address (the only type we support).
func IsV4Mapped(ip6 []byte) bool {
	// bytes 0-7 must be zero
	if binary.BigEndian.Uint64(ip6[0:8]) != 0 {
		return false
	}
	// bytes 8-11 must be 0x00 0x00 0xff 0xff
	return binary.BigEndian.Uint32(ip6[8:12]) == 0x0000ffff
}

func (p *PeerAddr) Save() {
	if p.Banned > p.Time {
		p.lastSaved = int64(p.Banned)
	} else {
		p.lastSaved = int64(p.Time)
	}
	peerdb_mutex.Lock()
	PeerDB.Put(qdb.KeyType(p.UniqID()), p.Bytes())
	//PeerDB.Sync()
	peerdb_mutex.Unlock()
}

func (p *PeerAddr) Ban(reason string) {
	now := time.Now().Unix()
	p.Banned = uint32(now)
	if p.Banned == 0 || p.BanReason == "" && reason != "" || now-p.lastSaved >= 60 {
		p.BanReason = reason
		p.Save()
	}
}

func (p *PeerAddr) Alive() {
	now := time.Now().Unix()
	p.Time = uint32(now)
	if !p.SeenAlive || p.FailCount != 0 || now-p.lastSaved >= 60 {
		p.SeenAlive = true
		p.FailCount = 0
		p.Save()
	}
}

// AliveIncoming is like Alive, but for a peer that has connected to us. We do not know its listening port (nor if it
// has any), so do not mark this address as seen alive, until we manage to connect to it ourselves.
func (p *PeerAddr) AliveIncoming() {
	now := time.Now().Unix()
	p.Time = uint32(now)
	if now-p.lastSaved >= 60 {
		p.Save()
	}
}

// Disconnected should be called when a connection to the peer ended without an error.
func (p *PeerAddr) Disconnected() {
	p.LastTry = uint32(time.Now().Unix())
	p.Save()
}

// Dead should be called when connecting to the peer failed, or the connection broke.
// Set network_ok to false if it might have been because of our own network being down.
// It does not touch p.Time, so the peer does not look like recently seen.
func (p *PeerAddr) Dead(network_ok bool) {
	p.LastTry = uint32(time.Now().Unix())
	if network_ok && p.Banned == 0 {
		if p.FailCount < 255 {
			p.FailCount++
		}
		if !p.SeenAlive && p.FailCount >= MaxNeverAliveFails {
			peerdb_mutex.Lock()
			PeerDB.Del(qdb.KeyType(p.UniqID()))
			peerdb_mutex.Unlock()
			common.CountSafe("PeersFailedDel")
			return
		}
	}
	p.Save()
}

// retryDelay returns how long to wait after the last attempt, before trying this peer again.
func (p *PeerAddr) retryDelay() time.Duration {
	if p.FailCount >= 8 { // 10 minutes * 2^8 is over 24 hours
		return RetryPeerAfterMax
	}
	return min(RetryPeerAfter<<p.FailCount, RetryPeerAfterMax)
}

// triedWithin returns true if the last attempt was made less than d ago.
func (p *PeerAddr) triedWithin(d time.Duration, now int64) bool {
	since := now - int64(p.LastTry)
	return p.LastTry != 0 && since >= 0 && since < int64(d/time.Second) // negative if the clock was changed
}

func (p *PeerAddr) Ip() string {
	return fmt.Sprintf("%d.%d.%d.%d:%d", p.Ip4[0], p.Ip4[1], p.Ip4[2], p.Ip4[3], p.Port)
}

func secs_to_str(t int) string {
	if t < 0 {
		return fmt.Sprint(t)
	}
	if t < 120 {
		return fmt.Sprintf("%d sec", t)
	}
	if t < 5*3600 {
		return fmt.Sprintf("%.2f min", float64(t)/60.0)
	}
	if t < 2*86400 {
		return fmt.Sprintf("%.2f hrs", float64(t)/3600.0)
	}
	return fmt.Sprintf("%.2f dys", float64(t)/(86400.0))
}

func (p *PeerAddr) String() (s string) {
	s = fmt.Sprintf("%21s  ", p.Ip())
	if p.Services == 0xffffffffffffffff {
		s += "Srv:ALL"
	} else {
		s += fmt.Sprintf("Srv:%3x", p.Services)
	}

	now := uint32(time.Now().Unix())
	if p.SeenAlive {
		s += "  ALI"
	} else {
		s += "     "
	}
	s += " " + secs_to_str(int(now)-int(p.Time))

	if p.Banned != 0 {
		s += "  BAN"
		if p.BanReason != "" {
			s += " (" + p.BanReason + ")"
		}
		s += " " + secs_to_str(int(now)-int(p.Banned))
	}

	if p.FailCount != 0 {
		s += fmt.Sprintf("  FAIL:%d", p.FailCount)
	}

	if p.NodeAgent != "" {
		s += "  [" + p.NodeAgent + "]"
	}

	if p.CameFromIP != nil {
		s += "  from "
		if len(p.CameFromIP) == 4 {
			s += fmt.Sprintf("%d.%d.%d.%d", p.CameFromIP[0], p.CameFromIP[1], p.CameFromIP[2], p.CameFromIP[3])
		} else {
			s += hex.EncodeToString(p.CameFromIP)
		}
	}

	return
}

type ManyPeers []*PeerAddr

func (mp ManyPeers) Len() int {
	return len(mp)
}

func (mp ManyPeers) Less(i, j int) bool {
	return mp[i].Time > mp[j].Time
}

func (mp ManyPeers) Swap(i, j int) {
	mp[i], mp[j] = mp[j], mp[i]
}

// GetRecentPeersExt fetches a given number of best (most recenty seen) peers.
func GetRecentPeers(limit uint, sort_result bool, ignorePeer func(*PeerAddr) bool) (res ManyPeers) {
	if proxyPeer != nil {
		if ignorePeer == nil || !ignorePeer(proxyPeer) {
			return ManyPeers{proxyPeer}
		}
		return ManyPeers{}
	}
	res = make(ManyPeers, 0)
	peerdb_mutex.Lock()
	PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
		ad := NewPeer(v)
		if ignorePeer == nil || !ignorePeer(ad) {
			res = append(res, ad)
			if !sort_result && len(res) >= int(limit) {
				return qdb.BR_ABORT
			}
		}
		return 0
	})
	peerdb_mutex.Unlock()
	if sort_result && len(res) > 0 {
		sort.Sort(res)
		if int(limit) < len(res) {
			res = res[:int(limit)]
		}
	}
	return
}

// sortUntried sorts by the number of failures first and then by the most recently seen.
func sortUntried(mp ManyPeers) {
	sort.Slice(mp, func(i, j int) bool {
		if mp[i].FailCount != mp[j].FailCount {
			return mp[i].FailCount < mp[j].FailCount
		}
		return mp[i].Time > mp[j].Time
	})
}

// GetPeersToTry returns (up to limit of each) peers that we could connect to now, the best ones first:
// alive - those we have connected to before, untried - those we have not.
// Peers that have been tried recently are only returned if there are no others.
func GetPeersToTry(limit int, services uint64, ignorePeer func(*PeerAddr) bool) (alive, untried ManyPeers) {
	if proxyPeer != nil {
		if !ignorePeer(proxyPeer) {
			alive = ManyPeers{proxyPeer}
		}
		return
	}
	var waiting ManyPeers
	now := time.Now().Unix()
	peerdb_mutex.Lock()
	PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
		p := NewPeer(v)
		if p.Banned != 0 || (p.Services&services) != services || ignorePeer(p) {
			return 0
		}
		if p.triedWithin(p.retryDelay(), now) {
			if !p.triedWithin(RetryPeerAnyway, now) {
				waiting = append(waiting, p)
			}
		} else if p.SeenAlive {
			alive = append(alive, p)
		} else {
			untried = append(untried, p)
		}
		return 0
	})
	peerdb_mutex.Unlock()

	if len(alive) == 0 && len(untried) == 0 {
		sort.Slice(waiting, func(i, j int) bool {
			return waiting[i].LastTry < waiting[j].LastTry
		})
		alive = waiting
	} else {
		sort.Sort(alive)
		sortUntried(untried)
	}
	alive = alive[:min(limit, len(alive))]
	untried = untried[:min(limit, len(untried))]
	return
}

// Reload returns the current record of the peer, or nil if it is banned or no longer in the DB.
func (p *PeerAddr) Reload() *PeerAddr {
	if p == proxyPeer {
		return p
	}
	peerdb_mutex.Lock()
	defer peerdb_mutex.Unlock()
	if v := PeerDB.Get(qdb.KeyType(p.UniqID())); v != nil {
		if p = NewPeer(v); p.Banned == 0 {
			return p
		}
	}
	return nil
}

func initSeeds(seeds []string, port uint16) {
	for i := range seeds {
		ad, er := net.LookupHost(seeds[i])
		if er == nil {
			//fmt.Println(len(ad), "addrs from", seeds[i])
			for j := range ad {
				ip := net.ParseIP(ad[j])
				if len(ip) == net.IPv6len {
					ip = ip.To4()
				}
				if len(ip) == net.IPv4len /*Ipv6 support disabled*/ {
					p := NewPeer(nil) // This inits Ip6 field accordingly
					p.Services = 0xFFFFFFFFFFFFFFFF
					copy(p.Ip4[:], ip)
					p.Port = port
					if dbp := PeerDB.Get(qdb.KeyType(p.UniqID())); dbp != nil {
						if _p := NewPeer(dbp); !_p.SeenAlive {
							_p.Time = p.Time
							_p.Save() // if we already had it, only update the time field
						}
					} else {
						p.Save()
					}
				}
			}
		} else {
			fmt.Println("initSeeds LookupHost", seeds[i], "-", er.Error())
		}
	}
}

// InitPeers should be called from the main thread.
func InitPeers(dir string) {
	PeerDB, _ = qdb.NewDB(dir+"peers3", true)

	if common.Testnet {
		MinUntriedPeers /= 2
		MinAlivePeers /= 2
		MaxPeersInDB /= 2
	}

	if cnt := removeNonIPv4(); cnt > 0 {
		fmt.Println("Removed", cnt, "IPv6 records from the peers database")
	}

	if ConnectOnly != "" {
		x := strings.Index(ConnectOnly, ":")
		if x == -1 {
			ConnectOnly = fmt.Sprint(ConnectOnly, ":", common.DefaultTcpPort)
		}
		oa, e := net.ResolveTCPAddr("tcp4", ConnectOnly)
		if e != nil {
			fmt.Println(e.Error(), ConnectOnly)
			os.Exit(1)
		}
		if len(oa.IP) == net.IPv6len {
			oa.IP = oa.IP.To4()
		}
		if len(oa.IP) != net.IPv4len {
			fmt.Println("ERROR: Could not resolve IPv4 address of", ConnectOnly)
			os.Exit(1)
		}
		proxyPeer = NewPeer(nil) // this sets Ip6 field to 00000000000000000000ffff
		proxyPeer.Services = Services
		copy(proxyPeer.Ip4[:], oa.IP)
		proxyPeer.Port = uint16(oa.Port)
		fmt.Printf("Connect to bitcoin network via %d.%d.%d.%d:%d\n",
			proxyPeer.Ip4[0], proxyPeer.Ip4[1], proxyPeer.Ip4[2], proxyPeer.Ip4[3], proxyPeer.Port)
	} else if NeedMorePeers() {
		RetrySeeds(time.Now())
	}
}

const (
	retrySeedsAfter    = time.Minute // query the DNS seeds again after that time...
	retrySeedsAfterMax = time.Hour   // ... doubling it each time, up to this value
)

var (
	nextSeedsQuery  time.Time
	seedsQueryDelay = retrySeedsAfter
)

// RetrySeeds queries the DNS seeds (in the background), unless it has been done recently.
// Call it when there is nobody to connect to, e.g. because the network was down when we were starting.
// It should be called from the main thread.
func RetrySeeds(now time.Time) {
	if ConnectOnly == "" && seedsQueryDue(now) {
		common.CountSafe("PeersSeedsQuery")
		go querySeeds()
	}
}

// seedsQueryDue returns true if it is time to query the seeds, in which case it also schedules the next time.
func seedsQueryDue(now time.Time) bool {
	if now.Before(nextSeedsQuery) {
		return false
	}
	nextSeedsQuery = now.Add(seedsQueryDelay)
	seedsQueryDelay = min(2*seedsQueryDelay, retrySeedsAfterMax)
	return true
}

func querySeeds() {
	switch common.DefaultTcpPort {
	case 8333: // mainnet
		initSeeds([]string{
			"dnsseed.bluematt.me",
			"seed.bitcoin.jonasschnelli.ch",
			"seed.btc.petertodd.net",
			"seed.bitcoin.sprovoost.nl",
			"dnsseed.emzy.de",
			"seed.bitcoin.wiz.biz",
			"seed.mainnet.achownodes.org",
		}, 8333)
	case 18333: // testnet3
		initSeeds([]string{
			"testnet-seed.bitcoin.jonasschnelli.ch",
			"seed.tbtc.petertodd.net",
			"testnet-seed.bluematt.me",
			"seed.testnet.achownodes.org",
		}, 18333)
	case 48333: // testnet4
		initSeeds([]string{
			"seed.testnet4.bitcoin.sprovoost.nl",
			"seed.testnet4.wiz.biz",
		}, 48333)
	}
}

func ClosePeerDB() {
	if PeerDB != nil {
		//fmt.Println("Closing peer DB")
		PeerDB.Sync()
		PeerDB.Defrag(true)
		PeerDB.Close()
		PeerDB = nil
	}
}
