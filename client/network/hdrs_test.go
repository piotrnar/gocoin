package network

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/qdb"
)

// addHeaders puts the headers in the block tree and returns their nodes.
func addHeaders(t testing.TB, hdrs [][]byte) (res []*chain.BlockTreeNode) {
	for _, h := range hdrs {
		bl, er := btc.NewBlock(h)
		if er != nil {
			t.Fatal(er)
		}
		common.BlockChain.BlockIndexAccess.Lock()
		res = append(res, common.BlockChain.AcceptHeader(bl))
		common.BlockChain.BlockIndexAccess.Unlock()
	}
	return
}

func locatorMsg(stop *btc.Uint256, hashes ...*btc.Uint256) []byte {
	b := new(bytes.Buffer)
	binary.Write(b, binary.LittleEndian, uint32(70015))
	btc.WriteVlen(b, uint64(len(hashes)))
	for _, h := range hashes {
		b.Write(h.Hash[:])
	}
	if stop == nil {
		stop = new(btc.Uint256)
	}
	b.Write(stop.Hash[:])
	return b.Bytes()
}

// takeSent returns the payload of the only message in the send buffer (or nil if there is none).
func (c *OneConnection) takeSent(t testing.TB, cmd string) []byte {
	msg := c.sendBuf[c.SendBufCons:c.SendBufProd]
	c.SendBufCons = c.SendBufProd
	if len(msg) == 0 {
		return nil
	}
	if !bytes.HasPrefix(msg[4:16], []byte(cmd+"\000")) || int(binary.LittleEndian.Uint32(msg[16:20])) != len(msg)-24 {
		t.Fatal("unexpected message", string(msg[4:16]), len(msg))
	}
	return msg[24:]
}

// TestLocators checks what we send for "getheaders" and "getblocks", with a stale branch in the block tree.
func TestLocators(t *testing.T) {
	easyChain(t)
	genesis := common.BlockChain.LastBlock()
	main := addHeaders(t, easyHeaders(10, 1))
	stale := addHeaders(t, easyHeaders(12, 2)) // e.g. we have not got its blocks
	unknown := btc.NewSha2Hash([]byte("unknown"))
	common.Last.SetBlock(main[9])

	c := testPeer()
	check := func(name string, from, to int, stop *btc.Uint256, locator ...*btc.Uint256) {
		t.Helper()
		var want_hdrs, want_invs []byte
		for _, n := range main[from:to] {
			want_hdrs = append(append(want_hdrs, n.BlockHeader[:]...), 0)
			want_invs = append(append(want_invs, 2, 0, 0, 0), n.BlockHash.Hash[:]...)
		}
		c.GetHeaders(locatorMsg(stop, locator...))
		if got := c.takeSent(t, "headers"); int(got[0]) != to-from || !bytes.Equal(got[1:], want_hdrs) {
			t.Error(name, "- wrong headers:", got[0], "expected", to-from)
		}
		if len(locator) == 0 {
			return // not allowed for "getblocks"
		}
		c.GetBlocks(locatorMsg(stop, locator...))
		if got := c.takeSent(t, "inv"); to == from && got != nil || to > from && !bytes.Equal(got[1:], want_invs) {
			t.Error(name, "- wrong inv")
		}
	}
	check("genesis", 0, 10, nil, genesis.BlockHash)
	check("middle", 5, 10, nil, main[4].BlockHash, genesis.BlockHash)
	check("our tip", 10, 10, nil, main[9].BlockHash, main[8].BlockHash, genesis.BlockHash)
	check("stale branch", 0, 10, nil, stale[4].BlockHash, stale[3].BlockHash, genesis.BlockHash)
	check("stale branch higher than us", 0, 10, nil, stale[11].BlockHash, stale[3].BlockHash, genesis.BlockHash)
	check("unknown blocks first", 3, 10, nil, unknown, main[2].BlockHash)
	check("no locator", 4, 10, main[3].BlockHash)
	c.GetHeaders(locatorMsg(nil, unknown))
	if got := c.takeSent(t, "headers"); got[0] != 10 {
		t.Error("nothing in common - headers:", got[0])
	}

	// after a reorg, and then back again
	common.Last.SetBlock(stale[11])
	main, stale = stale, main
	check("reorg", 0, 12, nil, stale[9].BlockHash, genesis.BlockHash)
	check("reorg, middle", 6, 12, nil, main[5].BlockHash)
	common.Last.SetBlock(stale[6])
	main, stale = stale[:7], main
	check("lower tip", 2, 7, nil, main[1].BlockHash)
	common.Last.SetBlock(genesis)
	check("only genesis", 0, 0, nil, genesis.BlockHash)
}

// TestHeadersLimit checks the maximum number of headers in one message.
func TestHeadersLimit(t *testing.T) {
	easyChain(t)
	nodes := addHeaders(t, easyHeaders(2100, 1))
	common.Last.SetBlock(nodes[2099])
	c := testPeer()
	c.GetHeaders(locatorMsg(nil, nodes[9].BlockHash))
	got := c.takeSent(t, "headers")
	if le, n := btc.VLen(got); le != 2000 || len(got) != n+2000*81 || !bytes.Equal(got[n:n+80], nodes[10].BlockHeader[:]) {
		t.Fatal("wrong headers", le, len(got))
	}
}

// TestSlowBigMessage checks that receiving a payload counts as getting data from the peer.
func TestSlowBigMessage(t *testing.T) {
	ours, his := net.Pipe()
	defer ours.Close()
	defer his.Close()
	c := testPeer()
	c.Conn = ours
	c.X.VersionReceived = true
	header_done := make(chan bool)
	go func() {
		msg := rawMsg("block", make([]byte, 1000))
		his.Write(msg[:24])
		<-header_done
		his.Write(msg[24:524]) // the rest of it is still on its way
	}()
	for i := 0; i < 1000 && c.recv.hdr_len < 24; i++ {
		c.FetchMessage()
	}
	old := time.Now().Add(-NoDataTimeout)
	close(header_done)
	for i := 0; i < 1000 && c.recv.datlen < 500; i++ {
		c.X.LastDataGot = old
		c.FetchMessage()
	}
	if c.recv.datlen != 500 || time.Since(c.X.LastDataGot) > NoDataTimeout/2 {
		t.Fatal("LastDataGot not updated", c.recv.datlen, c.X.LastDataGot)
	}
}

// TestCompactFallback checks that we quickly ask for the full block, if the compact one is of no use.
func TestCompactFallback(t *testing.T) {
	// corrupt compact blocks are stored in the current folder
	cwd, _ := os.Getwd()
	defer os.Chdir(cwd)
	if er := os.Chdir(t.TempDir()); er != nil {
		t.Fatal(er)
	}
	easyChain(t)
	common.BlockChain.Consensus.Enforce_SEGWIT = 1
	common.BlockChainSynchronized.Store(true)
	defer common.BlockChainSynchronized.Store(false)
	bad := easyBlock(testSegwitCoinbase(true, append([]byte{1}, make([]byte, 31)...)))
	c := testPeer()
	c.Node.SendCmpctVer = 2
	c.Node.Height = 1
	c.nextGetData = time.Now().Add(time.Minute)
	c.X.AllHeadersReceived = true
	c.X.VersionReceived = true
	c.X.LastDataGot = time.Now()
	c.lastSec = time.Now().Unix()
	pl := append(append([]byte(nil), bad[:80]...), make([]byte, 8)...)
	c.ProcessCmpctBlock(&BCmsg{pl: append(append(pl, 0, 1, 0), bad[81:]...)})
	c.Tick(time.Unix(c.lastSec, 0))
	hash := btc.NewSha2Hash(bad[:80])
	want := append(binary.LittleEndian.AppendUint32([]byte{1}, MSG_WITNESS_BLOCK), hash.Hash[:]...)
	if got := c.takeSent(t, "getdata"); !bytes.Equal(got, want) {
		t.Fatal("full block not requested")
	}
}

// TestAddrFromFuture checks that addresses with a time from the future are not stored.
func TestAddrFromFuture(t *testing.T) {
	var er error
	if peersdb.PeerDB, er = qdb.NewDB(t.TempDir()+"/peers3", true); er != nil {
		t.Fatal(er)
	}
	defer func() {
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	}()
	c := testPeer()
	add := func(ip byte, ahead time.Duration) bool {
		a := peersdb.NewPeer(nil)
		a.Time = uint32(time.Now().Add(ahead).Unix())
		a.Services = btc.SERVICE_SEGWIT | btc.SERVICE_NETWORK
		a.Ip4 = [4]byte{8, 8, 4, ip}
		a.Port = 8333
		before := peersdb.PeerDB.Count()
		c.ParseAddr(append([]byte{1}, a.Bytes()[:30]...))
		return peersdb.PeerDB.Count() > before
	}
	if !add(1, 0) || !add(2, 10*time.Minute) {
		t.Fatal("good address not taken")
	}
	if add(3, 2*time.Hour) {
		t.Fatal("address from the future taken")
	}
}

// TestTCPServerPortTaken checks that failing to open the port does not block closing of the node.
func TestTCPServerPortTaken(t *testing.T) {
	lis, er := net.Listen("tcp4", "127.0.0.1:0")
	if er != nil {
		t.Skip(er)
	}
	defer lis.Close()
	old_port, old_if := common.CFG.Net.TCPPort, common.CFG.Net.BindToIF
	defer func() {
		common.CFG.Net.TCPPort, common.CFG.Net.BindToIF = old_port, old_if
		next_tcp_server = time.Time{}
	}()
	common.CFG.Net.TCPPort = uint16(lis.Addr().(*net.TCPAddr).Port)
	common.CFG.Net.BindToIF = "127.0.0.1"
	now := time.Now()
	startTCPServer(now)
	for i := 0; tcpServerRunning(); i++ {
		if i == 200 {
			t.Fatal("TCP server still marked as started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if startTCPServer(now.Add(time.Second)); tcpServerRunning() {
		t.Fatal("started again too early")
	}
}
