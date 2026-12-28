package network

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

const (
	MaxAddrsPerMessage = 500
	MaxSharedPeers     = 10000            // max number of records in "peers" message (gocoin specific)
	SendBufSize        = 16 * 1024 * 1024 // If you'd have this much in the send buffer, disconnect the peer
	SendBufMinSize     = 64 * 1024        // The send buffer starts with this size and grows when needed

	GetHeadersTimeout    = 2 * time.Minute  // Timeout to receive headers
	VersionMsgTimeout    = 20 * time.Second // Timeout to receive the version message after connecting
	TCPDialTimeout       = 20 * time.Second // If it does not connect within this time, assume it dead
	NoDataTimeout        = 1 * time.Minute  // If no data received within this time, disconnect
	BlockDownloadTimeout = 2 * time.Minute  // If no block comes back within this time, disconnect

	MIN_PROTO_VERSION = 209

	HammeringMinReconnect    = 20 * time.Minute // If any incoming peer reconnects in below this time, ban it
	HammeringMaxAllowedCount = 5                // If reconnecting more than this many times within the time above, ban the IP
	HammeringExpirePeriod    = time.Minute      // Expite Hammering history interval

	ExpireCachedAfter = 20 * time.Minute /*If a block stays in the cache for that long, drop it*/

	MAX_PEERS_BLOCKS_IN_PROGRESS = 500
	MAX_BLOCKS_FORWARD_CNT       = 50000 // Never ask for a block higher than current top + this value
	MAX_GETDATA_FORWARD          = 2e6   // Keep asking a peer for blocks until having more than 2MB in progress
	MAX_GETDATA_FORWARD_FAST     = 16e6  // As above, but for the fastest peers during the chain sync

	// Peers without SERVICE_NETWORK only serve the last 288 blocks (BIP159) and may disconnect
	// us for asking about an older one. Keep some margin, as they may have a newer block already.
	LIMITED_PEER_BLOCKS = 280

	MAINTANENCE_PERIOD = time.Minute

	MAX_INV_HISTORY = 500

	MaxTxsAnnounced = 5000 // remember at least that many txs that we have last announced to each peer

	TxsCounterPeriod = time.Hour       // how long we remeber txs sent by a peer
	TxsCounterTick   = 6 * time.Second // 10 ticks per minute
	TxsCounterBufLen = TxsCounterPeriod / TxsCounterTick

	PeerTickPeriod  = 100 * time.Millisecond // run the peer's tick not more often than this
	InvsFlushPeriod = 10 * time.Millisecond  // send all the pending invs to the peer not more often than this

	MAX_GETMP_TXS  = 1e6
	MAX_LOCATOR_SZ = 101
)

var (
	Mutex_net                   sync.Mutex
	OpenCons                    map[uint64]*OneConnection = make(map[uint64]*OneConnection)
	openConsByID                map[uint32]*OneConnection = make(map[uint32]*OneConnection)
	InConsActive, OutConsActive uint32
	LastConnId                  uint32
	nonce                       [8]byte

	// Hammering protection (peers that keep re-connecting) map IPv4 => UnixTime
	HammeringMutex       sync.Mutex
	RecentlyDisconnected map[[4]byte]*RecentlyDisconnectedType = make(map[[4]byte]*RecentlyDisconnectedType)
)

type RecentlyDisconnectedType struct {
	time.Time
	Why   string
	Count uint
}

type NetworkNodeStruct struct {
	Agent         string
	Services      uint64
	Timestamp     uint64
	Nonce         [8]byte
	SendCmpctVer  uint64 // 64 bit field, as in the network protocol
	Version       uint32
	Height        uint32
	ReportedIp4   uint32
	DoNotRelayTxs bool
	SendHeaders   bool
	HighBandwidth bool
	WtxidRelay    bool // the peer wants txs to be announced by wtxid, and so does he (BIP339)
	VerackGot     bool
}

type ConnectionStatus struct {
	ConnectedAt         time.Time
	LastDataGot         time.Time // if we have no data for some time, we abort this conenction
	GetHeadersTimeOutAt time.Time
	LastSent            time.Time
	BlockDowloadTime    time.Duration

	Counters map[string]uint64

	LastCmdRcvd, LastCmdSent string

	LastBtsRcvd, LastBtsSent uint32
	Ticks                    uint64
	TotalNewHeadersCount     int
	GetHeadersSentAtPingCnt  uint64

	MaxSentBufSize int

	PingHistory    [PingHistoryLength]int
	PingHistoryIdx int
	InvsReceived   uint64

	PingSentCnt   uint64
	BlocksExpired uint64

	NewAddrsRcvd uint64
	AddrMsgsRcvd uint64

	BytesReceived, BytesSent uint64

	MinFeeSPKB         int64 // BIP 133
	LastMinFeePerKByte uint64

	TxsReceived int // During last hour

	// all the fields smaller than 64 bit are below, to compact the structure
	LastHeadersHeightAsk uint32
	GetBlocksDataNow     bool
	Incomming            bool
	VersionReceived      bool
	OurGetAddrDone       bool // Whether we shoudl issue another "getaddr"
	AllHeadersReceived   bool // keep sending getheaders until this is not set
	LastHeadersEmpty     bool
	GetHeadersInProgress bool
	GetAddrDone          bool
	IsSpecial            bool // Special connections get more debgs and are not being automatically dropped
	IsGocoin             bool
	Debug                bool
	Authorized           bool
	AuthMsgGot           bool
	AuthAckGot           bool
	ChainSynchronized    bool // Set by "authack" message (gocoin specific commmand)
}

type ConnInfo struct {
	PeerIp                string
	LocalAddr, RemoteAddr string

	NetworkNodeStruct
	ConnectionStatus

	BytesToSend      int
	BlocksInProgress int
	InvsToSend       int
	AveragePing      int
	InvsDone         int
	BlocksReceived   int

	ID              uint32
	Misbehave       uint16 // max value 1000
	GetMPInProgress bool   // This one is only set inside webui's hnadler (for sorted connections)
	HasImmunity     bool
}

type aesData struct {
	cipher.Block
	cipher.AEAD
	nonceSize int
}

type OneConnection struct {
	LastMsgTime     time.Time
	LastPingSent    time.Time
	nextMaintanence time.Time
	nextGetData     time.Time
	txsNxt          time.Time

	writing_thread_push chan bool

	net.Conn
	*aesData              // used for sending secured messages to/from authenticated hosts
	session  *authSession // used instead of aesData, if the peer knows version 2 of the protocol
	*peersdb.PeerAddr
	unfinished_getdata *bytes.Buffer

	GetMP              chan bool
	counters           map[string]uint64
	GetBlockInProgress map[btc.BIDX]*oneBlockDl
	why_disconnected   string
	ban_reason         string

	blocksreceived []time.Time
	PendingInvs    []*[36]byte // List of pending INV to send and the mutex protecting access to it
	PingInProgress []byte
	authChallenge  []byte // the random data we sent in our "xauth", to be returned in "authack"
	authPubkey     []byte // public key from the peer's "xauth", if it is one of our friends

	InvDone struct {
		Map     map[uint64]uint32
		History []uint64
		Idx     int
	}

	txsAnnounced announcedTxs // the peer can only get these txs from us

	// Messages reception state machine:
	recv struct {
		cmd     string
		dat     []byte
		hdr_len uint
		pl_len  uint
		datlen  uint
		hdr     [24]byte
		decrypt bool
		vouched bool // version 2: the sender has verified the data
		magicok bool
	}

	Node NetworkNodeStruct // Data from the version message
	X    ConnectionStatus

	writing_thread_done      sync.WaitGroup
	keepBlocksOver           int
	getDataWindow            int // adjusted by updateGetDataWindow(), only used by the connection's own thread
	SendBufProd, SendBufCons int
	misbehave                int         // When it reaches 1000 witin one hour, ban it
	misbehave_history        [][2]uint16 // [0] : time, [1] value added
	lastSec                  int64       // Ping stats
	txsCurIdx                int
	txsCha                   [TxsCounterBufLen]uint32 // we need this to count txs received only within last hour

	sync.Mutex  // protects concurent access to any fields inside this structure
	sendInvsNow sys.SyncBool

	// Message sending state machine: a ring buffer that grows on demand, up to SendBufSize.
	// Its length is always a power of two.
	sendBuf []byte

	ConnID uint32
	broken bool // flag that the conenction has been broken / shall be disconnected
	dead   bool // If set the alive time in PeersDB will ne moved back
	banit  bool // Ban this client after disconnecting
	drop   bool // disconenct this peer when all blocks finish downloading
}

type oneBlockDl struct {
	hash          *btc.Uint256
	start         time.Time
	col           *CmpctBlockCollector
	SentAtPingCnt uint64
}

type BCmsg struct {
	cmd     string
	pl      []byte
	crypted bool
	trusted bool
}

func NewConnection(ad *peersdb.PeerAddr) (c *OneConnection) {
	c = new(OneConnection)
	c.PeerAddr = ad
	c.GetBlockInProgress = make(map[btc.BIDX]*oneBlockDl)
	c.ConnID = atomic.AddUint32(&LastConnId, 1)
	c.counters = make(map[string]uint64)
	c.InvDone.Map = make(map[uint64]uint32, MAX_INV_HISTORY)
	c.GetMP = make(chan bool, 1)
	c.sendBuf = make([]byte, SendBufMinSize)
	c.writing_thread_push = make(chan bool, 1)
	return
}

func (conn *OneConnection) addToList() {
	OpenCons[conn.PeerAddr.UniqID()] = conn
	openConsByID[conn.ConnID] = conn
}

func (conn *OneConnection) delFromList() {
	delete(OpenCons, conn.PeerAddr.UniqID())
	delete(openConsByID, conn.ConnID)
}

func (v *OneConnection) cntLockInc(name string) {
	if !common.NoCounters.Get() {
		v.Mutex.Lock()
		v.counters[name]++
		v.Mutex.Unlock()
	}
}

func (v *OneConnection) cntInc(name string) {
	if !common.NoCounters.Get() {
		v.counters[name]++
	}
}

func (v *OneConnection) cntAdd(name string, val uint64) {
	if !common.NoCounters.Get() {
		v.counters[name] += val
	}
}

func (c *OneConnection) Encrypt(plain []byte) (res []byte, er error) {
	if c.aesData == nil {
		er = errors.New("c.aesData is nil")
		return
	}
	ns := c.aesData.nonceSize
	nonce := make([]byte, ns, ns+len(plain)+16)
	rand.Read(nonce)
	x := c.aesData.AEAD.Seal(nonce, nonce, plain, nil)
	if &x[0] != &nonce[0] {
		panic("c.aesData.AEAD.Seal should not had changed the address")
	}
	return x, nil
}

func (c *OneConnection) Decrypt(cipher []byte) (res []byte, er error) {
	ns := c.aesData.nonceSize
	if len(cipher) < ns {
		er = errors.New("ciphertext too short")
		return
	}
	res, er = c.aesData.AEAD.Open(nil, cipher[:ns], cipher[ns:], nil)
	return
}

// MutexSetBool does a mutex protected assignment of val to addr.
func (v *OneConnection) MutexSetBool(addr *bool, val bool) {
	v.Mutex.Lock()
	*addr = val
	v.Mutex.Unlock()
}

// MutexGetBool does a mutex protected read of the value of addr and returns it.
func (v *OneConnection) MutexGetBool(addr *bool) (val bool) {
	v.Mutex.Lock()
	val = *addr
	v.Mutex.Unlock()
	return
}

// call it with locked mutex!
func (v *OneConnection) BytesToSent() int {
	return (v.SendBufProd - v.SendBufCons) & (len(v.sendBuf) - 1)
}

// makeSendRoom makes sure that more than the given number of bytes can be appended
// to sendBuf, enlarging it if needed. We never allow the buffer to be totally full,
// because then the producer would be equal to the consumer.
// Returns false if that would make the buffer bigger than SendBufSize.
// call it with locked mutex!
func (c *OneConnection) makeSendRoom(need int) bool {
	used := c.BytesToSent()
	size := len(c.sendBuf)
	if size-used > need {
		return true
	}
	for size-used <= need {
		if size >= SendBufSize {
			return false
		}
		size <<= 1
	}
	// Move the pending data to the beginning of the new buffer. Note that the writing
	// thread may be sending from the old buffer right now. That is fine, as the old
	// buffer stays intact and the data keeps its order: when the thread is done, it
	// only moves SendBufCons forward, by the number of bytes it has sent.
	nb := make([]byte, size)
	if c.SendBufProd >= c.SendBufCons {
		copy(nb, c.sendBuf[c.SendBufCons:c.SendBufProd])
	} else {
		n := copy(nb, c.sendBuf[c.SendBufCons:])
		copy(nb[n:], c.sendBuf[:c.SendBufProd])
	}
	c.sendBuf = nb
	c.SendBufCons = 0
	c.SendBufProd = used
	return true
}

// call it with unlocked mutex!
func (c *OneConnection) SendingPaused() (res bool) {
	c.Mutex.Lock()
	res = c.BytesToSent() > SendBufSize/2
	c.Mutex.Unlock()
	return
}

func (v *OneConnection) GetStats(res *ConnInfo) {
	v.Mutex.Lock()
	res.ID = v.ConnID
	res.PeerIp = v.PeerAddr.Ip()
	if v.Conn != nil {
		res.LocalAddr = v.Conn.LocalAddr().String()
		res.RemoteAddr = v.Conn.RemoteAddr().String()
	}
	res.NetworkNodeStruct = v.Node
	res.ConnectionStatus = v.X
	res.BytesToSend = v.BytesToSent()
	res.BlocksInProgress = len(v.GetBlockInProgress)
	res.InvsToSend = len(v.PendingInvs)
	res.AveragePing = v.GetAveragePing()

	res.Counters = make(map[string]uint64, len(v.counters))
	for k, v := range v.counters {
		res.Counters[k] = v
	}

	res.InvsDone = len(v.InvDone.History)
	res.BlocksReceived = len(v.blocksreceived)
	res.GetMPInProgress = len(v.GetMP) != 0
	res.Misbehave = uint16(v.misbehave)

	v.Mutex.Unlock()
}

func (c *OneConnection) SendRawMsg(cmd string, pl []byte, encrypt bool) (e error) {
	c.Mutex.Lock()

	/*if c.X.Debug {
		fmt.Println(c.ConnID, "sent", cmd, len(pl))
	}*/

	if !c.broken {
		need := len(pl) + 24
		sealed := c.session != nil && c.session.sealing
		if sealed {
			need += c.session.send.Overhead()
		} else if encrypt && c.aesData != nil {
			need += c.aesData.nonceSize + c.aesData.AEAD.Overhead() // encryption makes it longer
		}
		if !c.makeSendRoom(need) {
			bytes_left := len(c.sendBuf) - c.BytesToSent()
			c.Mutex.Unlock()
			fmt.Println(c.PeerAddr.Ip(), c.Node.Version, c.Node.Agent, "Peer Send Buffer Overflow @",
				cmd, bytes_left, need, c.SendBufProd, c.SendBufCons, c.BytesToSent())
			c.DoS("SendBufferOverflow")
			common.CountSafe("PeerSendOverflow")
			return errors.New("send buffer overflow")
		}

		if !common.NoCounters.Get() {
			ssent := "sent_" + cmd
			ssbts := "sbts_" + cmd
			c.cntInc(ssent)
			c.cntAdd(ssbts, uint64(len(pl)))
			common.CountSafe(ssent)
			common.CountSafeAdd(ssbts, uint64(len(pl)))
		}
		var sbuf [24]byte

		c.X.LastCmdSent = cmd
		c.X.LastBtsSent = uint32(len(pl))

		binary.LittleEndian.PutUint32(sbuf[0:4], common.Version)
		copy(sbuf[0:4], common.Magic[:])
		copy(sbuf[4:16], cmd)

		if sealed {
			length := uint32(len(pl)+c.session.send.Overhead()) | msgFlagSealed
			if encrypt {
				length |= msgFlagVouched
			}
			binary.LittleEndian.PutUint32(sbuf[16:20], length)
			pl = c.session.seal(sbuf[4:20], pl)
		} else if encrypt {
			var er error
			if pl, er = c.Encrypt(pl); er != nil {
				c.Mutex.Unlock()
				fmt.Println("Encryption failed:", er.Error())
				return er
			}
			binary.LittleEndian.PutUint32(sbuf[16:20], uint32(len(pl))|msgFlagSealed)
		} else { // if the node sent us xauth, it will not check the cehcksum, so save time
			binary.LittleEndian.PutUint32(sbuf[16:20], uint32(len(pl)))
			if c.aesData == nil && c.session == nil {
				sh := btc.Sha2Sum(pl[:])
				copy(sbuf[20:24], sh[:4])
			}
		}
		c.append_to_send_buffer(sbuf[:])
		c.append_to_send_buffer(pl)

		if x := c.BytesToSent(); x > c.X.MaxSentBufSize {
			c.X.MaxSentBufSize = x
		}
	}
	c.Mutex.Unlock()
	select {
	case c.writing_thread_push <- true:
	default:
	}
	return
}

// append_to_send_buffer assumes that there is enough room inside sendBuf.
func (c *OneConnection) append_to_send_buffer(d []byte) {
	room_left := len(c.sendBuf) - c.SendBufProd
	if room_left >= len(d) {
		copy(c.sendBuf[c.SendBufProd:], d)
	} else {
		copy(c.sendBuf[c.SendBufProd:], d[:room_left])
		copy(c.sendBuf[:], d[room_left:])
	}
	c.SendBufProd = (c.SendBufProd + len(d)) & (len(c.sendBuf) - 1)
}

func (c *OneConnection) Disconnect(dead bool, why string) {
	c.Mutex.Lock()
	if c.X.Debug {
		fmt.Print("Disconnect " + c.PeerAddr.Ip() + " (" + c.Node.Agent + ") because -" + why + "-\n> ")
		//fmt.Println("LastCmdSent:", c.X.LastCmdSent, c.X.LastBtsSent, "   LastCmdRcvd:", c.X.LastCmdRcvd, c.X.LastBtsRcvd)
	}
	c.dead = dead
	c.broken = true
	c.why_disconnected = why
	c.Mutex.Unlock()
}

func (c *OneConnection) IsBroken() (res bool) {
	c.Mutex.Lock()
	res = c.broken
	c.Mutex.Unlock()
	return
}

func (c *OneConnection) DoS(why string) {
	common.CountSafe("Ban" + why)
	c.Mutex.Lock()
	if c.X.Debug || c.X.Authorized {
		fmt.Print("BAN " + c.PeerAddr.Ip() + " (" + c.Node.Agent + ") because " + why + "\n> ")
	}
	c.banit = true
	c.ban_reason = why
	c.broken = true
	c.Mutex.Unlock()
}

func (c *OneConnection) expire_misbehave(now int64) {
	c.Mutex.Lock()
	defer c.Mutex.Unlock()
	if len(c.misbehave_history) > 0 {
		var idx, sub int
		for {
			// we only store the lowest 16 bits of the time
			tim := (now &^ 0xffff) | int64(c.misbehave_history[idx][0])
			if tim > now {
				tim -= 0x10000 // it was recorded before these 16 bits wrapped around
			}
			if now-tim < 3600 {
				break
			}
			// this record has expired
			sub += int(c.misbehave_history[idx][1])
			if idx++; idx == len(c.misbehave_history) {
				if c.X.Debug {
					fmt.Println("Un-misbehave "+c.PeerAddr.Ip(), "from", c.misbehave, "to zero")
				}
				c.misbehave = 0
				c.misbehave_history = nil
				return
			}
		}
		if idx > 0 {
			c.misbehave -= sub
			c.misbehave_history = c.misbehave_history[idx:]
			if c.X.Debug {
				fmt.Println("Un-misbehave "+c.PeerAddr.Ip(), "by", sub, "to", c.misbehave, "-", len(c.misbehave_history), "left")
			}
		}
	}
}

func (c *OneConnection) Misbehave(why string, how_much int) (res bool) {
	c.Mutex.Lock()
	if c.X.Debug || c.X.Authorized {
		fmt.Print("Misbehave ", c.PeerAddr.Ip(), " (", c.Node.Agent, ") because ", why, " - add ", how_much, " to ", c.misbehave, "\n> ")
	}
	if !c.banit {
		counter := "Bad" + why
		common.CountSafe(counter)
		c.cntInc(counter)
		c.misbehave += how_much
		c.misbehave_history = append(c.misbehave_history, [2]uint16{uint16(time.Now().Unix()), uint16(how_much)})
		if c.misbehave >= 1000 {
			common.CountSafe("BanMisbehave")
			res = true
			c.banit = true
			c.ban_reason = "Bad" + why
			c.broken = true
			//fmt.Print("Ban " + c.PeerAddr.Ip() + " (" + c.Node.Agent + ") because " + why + "\n> ")
		}
	} else {
		common.CountSafe("Misb" + why)
	}
	c.Mutex.Unlock()
	return
}

func (c *OneConnection) HandleError(e error) error {
	if nerr, ok := e.(net.Error); ok && nerr.Timeout() {
		//fmt.Println("Just a timeout - ignore")
		return nil
	}
	c.recv.hdr_len = 0
	c.recv.dat = nil
	c.recv.magicok = false
	c.Disconnect(true, "Error:"+e.Error())
	return e
}

func (c *OneConnection) FetchMessage() (ret *BCmsg, timeout_or_data bool) {
	var e error
	var n int

	for c.recv.hdr_len < 24 {
		n, e = common.SockRead(c.Conn, c.recv.hdr[c.recv.hdr_len:24])
		if n < 0 {
			n = 0
		} else {
			timeout_or_data = true
		}
		c.Mutex.Lock()
		if n > 0 {
			c.X.BytesReceived += uint64(n)
			c.X.LastDataGot = time.Now()
			lastNetData.Store(c.X.LastDataGot.Unix())
			c.recv.hdr_len += uint(n)
		}
		if e != nil {
			c.Mutex.Unlock()
			c.HandleError(e)
			return // Make sure to exit here, in case of timeout
		}

		if !c.recv.magicok && c.recv.hdr_len >= 4 {
			if !bytes.Equal(c.recv.hdr[:4], common.Magic[:]) {
				if c.X.Debug {
					fmt.Printf("BadMagic from %s %s \n hdr:%s  n:%d\n R: %s %d / S: %s %d\n> ", c.PeerAddr.Ip(), c.Node.Agent,
						hex.EncodeToString(c.recv.hdr[:c.recv.hdr_len]), n,
						c.X.LastCmdRcvd, c.X.LastBtsRcvd, c.X.LastCmdSent, c.X.LastBtsSent)
				}
				c.Mutex.Unlock()
				common.CountSafe("NetBadMagic")
				c.Disconnect(false, "NetBadMagic")
				return
			}
			c.recv.magicok = true
		}
		if c.broken {
			c.Mutex.Unlock()
			return
		}
		if c.recv.hdr_len == 24 {
			if c.recv.cmd = strings.TrimRight(string(c.recv.hdr[4:16]), "\000"); !knownCmds[c.recv.cmd] {
				c.recv.cmd = unknownCmd
			}
			c.recv.pl_len = uint(binary.LittleEndian.Uint32(c.recv.hdr[16:20]))
			c.recv.vouched = false
			if c.recv.decrypt = (c.recv.pl_len & msgFlagSealed) != 0; c.recv.decrypt {
				c.recv.pl_len &^= msgFlagSealed
				if c.session != nil {
					c.recv.vouched = (c.recv.pl_len & msgFlagVouched) != 0
					c.recv.pl_len &^= msgFlagVouched
				}
			}
			c.Mutex.Unlock()
		} else {
			if c.recv.hdr_len > 24 {
				panic(fmt.Sprint("ERROR: hdr_len > 24 after receiving ", n, " bytes"))
			}
			c.Mutex.Unlock()
			return
		}
	}

	// Check it before anything below needs the key (any peer can set the "encrypted" bit).
	if c.recv.decrypt && c.aesData == nil && c.session == nil {
		fmt.Println(c.PeerAddr.Ip(), "- got encrypted msg", c.recv.cmd, "but have no key")
		c.DoS("MsgNoKey")
		return
	}
	if !c.recv.decrypt && c.session != nil && c.session.recvCnt > 0 {
		c.authFailed("AuthPlainMsg") // once he has started sealing, he never stops
		return
	}

	if c.recv.pl_len > 0 {
		if c.recv.dat == nil {
			msi := maxmsgsize(c.recv.cmd)
			if !c.X.Authorized && (c.recv.cmd == "getmp" || c.recv.cmd == "peers") {
				msi = 1024 // we ignore it anyway, so do not let anyone make us allocate megabytes
			}
			if c.recv.decrypt {
				msi += 16 // GCM tag
				if c.session == nil {
					msi += uint(c.aesData.nonceSize)
				}
			}
			if c.recv.pl_len > msi {
				c.DoS("Big-" + c.recv.cmd)
				return
			}
			c.Mutex.Lock()
			c.recv.dat = make([]byte, c.recv.pl_len)
			c.recv.datlen = 0
			c.Mutex.Unlock()
		}
		if c.recv.datlen < c.recv.pl_len {
			n, e = common.SockRead(c.Conn, c.recv.dat[c.recv.datlen:])
			if n < 0 {
				n = 0
			} else {
				timeout_or_data = true
			}
			if n > 0 {
				c.Mutex.Lock()
				c.X.BytesReceived += uint64(n)
				c.X.LastDataGot = time.Now() // a big message may take longer than NoDataTimeout
				lastNetData.Store(c.X.LastDataGot.Unix())
				c.recv.datlen += uint(n)
				c.Mutex.Unlock()
				if c.recv.datlen > c.recv.pl_len {
					fmt.Println(c.PeerAddr.Ip(), "is sending more of", c.recv.cmd, "then it should have", c.recv.datlen, c.recv.pl_len)
					c.DoS("MsgSizeMismatch")
					return
				}
			}
			if e != nil {
				c.HandleError(e)
				return
			}
			if c.MutexGetBool(&c.broken) || c.recv.datlen < c.recv.pl_len {
				return
			}
		}
	}

	if c.recv.decrypt {
		var plain []byte
		var er error
		if c.session != nil {
			plain, er = c.session.open(c.recv.hdr[4:20], c.recv.dat)
		} else {
			plain, er = c.Decrypt(c.recv.dat)
		}
		if er != nil {
			fmt.Println(c.PeerAddr.Ip(), "- decryption error:", er.Error())
			if c.session != nil {
				c.authFailed("MsgAuthError")
			} else {
				c.DoS("MsgAuthError")
			}
			return
		}
		c.recv.dat = plain
		//fmt.Println(c.PeerAddr.Ip(), "- got encrypted", c.recv.cmd)
	} else if !c.X.VersionReceived {
		// only verify the checksum on the first message, as it is pretty pointless task
		sh := btc.Sha2Sum(c.recv.dat)
		if !bytes.Equal(c.recv.hdr[20:24], sh[:4]) {
			//fmt.Println(c.PeerAddr.Ip(), "Msg checksum error")
			c.DoS("MsgBadChksum")
			return
		}
	}

	ret = new(BCmsg)
	ret.cmd = c.recv.cmd
	ret.pl = c.recv.dat
	if c.recv.decrypt {
		ret.crypted = true
		// in version 1 encrypting the message means vouching for its data
		ret.trusted = c.X.Authorized && (c.session == nil || c.recv.vouched)
	}

	c.Mutex.Lock()
	c.recv.hdr_len = 0
	c.recv.dat = nil
	c.recv.magicok = false

	c.X.LastCmdRcvd = ret.cmd
	c.X.LastBtsRcvd = uint32(len(ret.pl))

	if !common.NoCounters.Get() {
		srcvd := "rcvd_" + ret.cmd
		srbts := "rbts_" + ret.cmd
		c.cntInc(srcvd)
		c.cntAdd(srbts, uint64(len(ret.pl)))
		c.Mutex.Unlock()
		common.CountSafe(srcvd)
		common.CountSafeAdd(srbts, uint64(len(ret.pl)))
	} else {
		c.Mutex.Unlock()
	}

	c.LastMsgTime = time.Now()

	/*if c.X.Debug {
		fmt.Println(c.ConnID, "rcvd", cmd.cmd, len(cmd.pl))
	}*/

	return
}

// Check c.X.AuthAckGot before calling this function
func (c *OneConnection) GetMPNow() {
	if common.Get(&common.CFG.TXPool.Enabled) {
		select {
		case c.GetMP <- true:
		default:
			fmt.Println(c.ConnID, "GetMP channel full")
		}
	}
}

func (c *OneConnection) writing_thread() {
	for !c.IsBroken() {
		c.Mutex.Lock() // protect access to c.SendBufProd

		if c.SendBufProd == c.SendBufCons {
			c.Mutex.Unlock()
			// Wait for a new write (SendRawMsg) or for the connection to be closed
			// (runCleanup) - both push the channel. But time out, just in case.
			select {
			case <-c.writing_thread_push:
			case <-time.After(time.Second):
			}
			continue
		}

		// Take the continuous part of the pending data. Get the slice while holding
		// the mutex, as SendRawMsg() may replace c.sendBuf with a bigger one.
		end := c.SendBufProd
		if end < c.SendBufCons {
			end = len(c.sendBuf)
		}
		buf := c.sendBuf[c.SendBufCons:end]
		c.Mutex.Unlock() // unprotect access to c.SendBufProd

		n, e := common.SockWrite(c.Conn, buf)
		if n > 0 {
			c.Mutex.Lock()
			c.X.LastSent = time.Now()
			c.X.BytesSent += uint64(n)
			c.SendBufCons = (c.SendBufCons + n) & (len(c.sendBuf) - 1)
			c.Mutex.Unlock()
		} else if e != nil {
			c.Disconnect(true, "SendErr:"+e.Error())
		} else if n < 0 {
			// It comes here if we could not send a single byte because of BW limit
			time.Sleep(10 * time.Millisecond)
		}
	}
	c.writing_thread_done.Done()
}

func ConnectionActive(ad *peersdb.PeerAddr) (yes bool) {
	Mutex_net.Lock()
	_, yes = OpenCons[ad.UniqID()]
	Mutex_net.Unlock()
	return
}

// unknownCmd replaces the name of any message that is not in knownCmds. A peer can put anything there, while we use it
// for the names of the counters (which are never removed, so they would take all the memory) and show it in the UI.
const unknownCmd = "unknown"

var knownCmds = func() (res map[string]bool) {
	res = make(map[string]bool)
	for _, cmd := range strings.Fields(`version verack addr addrv2 sendaddrv2 inv getdata notfound getblocks getheaders
		headers sendheaders block tx getaddr mempool ping pong reject alert feefilter wtxidrelay sendtxrcncl
		sendcmpct cmpctblock getblocktxn blocktxn filterload filteradd filterclear merkleblock
		getcfilters cfilter getcfheaders cfheaders getcfcheckpt cfcheckpt
		auth xauth authack getmp getmpdone getpeers peers`) {
		res[cmd] = true
	}
	return
}()

// maxmsgsize returns maximum accepted payload size of a given type of message.
// For wider compatibility, we assume that any var_len may be up to 9 bytes.
func maxmsgsize(cmd string) uint {
	switch cmd {
	case "inv":
		return 9 + 50000*36 // the spec says "max 50000 entries"
	case "tx":
		return 500e3 // max segwit tx size 500KB
	case "addr":
		return 9 + 1000*30 // max 1000 addrs
	case "block":
		return 4e6 // max segwit block size 4MB
	case "getblocks":
		return 4 + 9 + MAX_LOCATOR_SZ*32 + 32
	case "getdata":
		return 9 + 50000*36 // core: MAX_INV_SZ = 50000
	case "headers":
		return 9 + 2000*89 // core: MAX_HEADERS_RESULTS = 2000
	case "getheaders":
		return 4 + 9 + MAX_LOCATOR_SZ*32 + 32
	case "cmpctblock":
		return 1e6 // 1MB shall be enough
	case "getblocktxn":
		return 1e6 // 1MB shall be enough
	case "blocktxn":
		return 4e6 // all txs that can fit withing max size block
	case "notfound":
		return 9 + 50000*36 // same as maximum size of getdata
	case "getmp":
		return 9 + 8*MAX_GETMP_TXS
	case "peers":
		return 9 + MaxSharedPeers*30
	default:
		return 1024 // Any other type of block: maximum 1KB payload limit
	}
}

func NetCloseAll() {
	sta := time.Now()
	fmt.Println("Closing network")
	common.NetworkClosed.Set()
	common.Set(&common.ListenTCP, false)
	Mutex_net.Lock()
	if InConsActive > 0 || OutConsActive > 0 {
		for _, v := range OpenCons {
			v.Disconnect(false, "CloseAll")
		}
	}
	Mutex_net.Unlock()
	time.Sleep(1e9) // give one second for WebUI requests to complete
	// now wait for all the connections to close
	for {
		Mutex_net.Lock()
		all_done := len(OpenCons) == 0
		Mutex_net.Unlock()
		if all_done {
			return
		}
		if time.Since(sta) > 5*time.Second {
			Mutex_net.Lock()
			fmt.Println("Still have open connections:", InConsActive, OutConsActive, len(OpenCons), "- please report")
			Mutex_net.Unlock()
			break
		}
		time.Sleep(1e7)
	}
	for tcpServerRunning() {
		time.Sleep(1e7) // give one second for all the pending messages to get processed
	}
}

// Return *OneConnection from given connection ID
func GetConnFromID(conid uint32) (c *OneConnection) {
	Mutex_net.Lock()
	c = openConsByID[conid]
	Mutex_net.Unlock()
	return
}

func DropPeer(conid uint32) {
	if v := GetConnFromID(conid); v != nil {
		v.Disconnect(false, "FromUI")
	} else {
		fmt.Println("DropPeer: There is no such an active connection", conid)
	}
}

// BanPeer is called from UI. It bans the peer and drops the connection with it, if there is any.
func BanPeer(ad *peersdb.PeerAddr) {
	Mutex_net.Lock()
	v := OpenCons[ad.UniqID()]
	Mutex_net.Unlock()
	if v != nil {
		v.DoS("FromUI")
	}
	ad.Ban("FromUI")
}

// GetMP() is called from UI, to force asking the given peer for its mempool
func GetMP(conid uint32) {
	if v := GetConnFromID(uint32(conid)); v != nil {
		v.Mutex.Lock()
		yes := v.X.AuthAckGot // don't bother if we are not authorized there
		v.Mutex.Unlock()
		if yes {
			v.GetMPNow()
		}
	} else {
		fmt.Println("GetMP: There is no such an active connection", conid)
	}
}

func GetMoreHeaders() {
	Mutex_net.Lock()
	for _, v := range OpenCons {
		v.ReceiveHeadersNow()
	}
	Mutex_net.Unlock()
}

func BlocksToGetCnt() (res int) {
	MutexRcv.Lock()
	res = len(BlocksToGet)
	MutexRcv.Unlock()
	return
}

// AnyBlocksToGetAbove returns true if we still want to get any block higher than the given height.
// The other ones only belong to side branches, and it may be that no peer is able to serve them.
func AnyBlocksToGetAbove(height uint32) bool {
	MutexRcv.Lock()
	defer MutexRcv.Unlock()
	for _, v := range BlocksToGet { // during the chain sync it ends almost immediately
		if v.BlockTreeNode.Height > height {
			return true
		}
	}
	return false
}

// WatchAllBlocksToGet makes sure that we eventually give up on all the pending blocks, if
// nobody serves them to us. Call it just after leaving the chain-sync mode, as the blocks
// learned during that mode are not pinned to any peer, so nothing else would do it.
func WatchAllBlocksToGet() {
	MutexRcv.Lock()
	for idx := range BlocksToGet {
		BlocksToGetFailed[idx] = struct{}{}
	}
	BlocksToGetFailedCheck = time.Time{}
	MutexRcv.Unlock()
}

// UnpinAllBlocksToGet removes the OnlyFetchFrom restriction from all the pending
// blocks, so any peer can serve them to us. Called when getting back into the
// chain-sync mode, after the node has fallen too far behind the header chain.
func UnpinAllBlocksToGet() {
	MutexRcv.Lock()
	for _, v := range BlocksToGet {
		if len(v.OnlyFetchFrom) != 0 {
			v.OnlyFetchFrom = nil
			common.CountSafe("BlockUnpinnedResync")
		}
	}
	MutexRcv.Unlock()
}

// we do some things differenty during IBD
func doingChainSync() bool {
	return !common.BlockChainSynchronized.Load()
}

func init() {
	rand.Read(nonce[:])
}
