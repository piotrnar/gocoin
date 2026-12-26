package network

import (
	"net"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/qdb"
)

// TestAuthPeersExchange runs both ends of a connection, to check that after
// authenticating each other, they ask for the known peers and get the response.
func TestAuthPeersExchange(t *testing.T) {
	var e error
	if peersdb.PeerDB, e = qdb.NewDB(t.TempDir()+"/peers3", true); e != nil {
		t.Fatal(e)
	}
	old_sec, old_pub, old_ua := common.SecretKey, common.PublicKeyBin, common.UserAgent
	old_last, old_keys := common.Last.Block, AuthPubkeys
	old_srv, old_sync := common.Services, common.BlockChainSynchronized.Load()
	defer func() {
		common.SecretKey, common.PublicKeyBin, common.UserAgent = old_sec, old_pub, old_ua
		common.Last.Block, AuthPubkeys = old_last, old_keys
		common.Services = old_srv
		common.BlockChainSynchronized.Store(old_sync)
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	}()

	// both ends share the global state, so they are the same node talking to itself
	common.SecretKey = make([]byte, 32)
	common.SecretKey[31] = 7
	common.PublicKeyBin = btc.PublicFromPrivate(common.SecretKey, true)
	common.UserAgent = "/Gocoin:test/"
	common.Services = btc.SERVICE_NETWORK | btc.SERVICE_SEGWIT
	common.BlockChainSynchronized.Store(true)
	common.Last.Block = &chain.BlockTreeNode{BlockHash: new(btc.Uint256)}
	AuthPubkeys = [][]byte{common.PublicKeyBin}

	p := peersdb.NewPeer(nil)
	p.Ip4, p.Port, p.Services = [4]byte{1, 2, 3, 4}, 8333, 9
	p.Alive()

	lis, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer lis.Close()
	out, e := net.Dial("tcp4", lis.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	in, e := lis.Accept()
	if e != nil {
		t.Fatal(e)
	}

	var cons [2]*OneConnection
	done := make(chan bool, 2)
	for i, s := range []net.Conn{out, in} {
		ad := peersdb.NewPeer(nil)
		ad.Ip4 = [4]byte{5, 6, 7, byte(i)}
		c := NewConnection(ad)
		c.Conn = s
		c.X.ConnectedAt = time.Now()
		c.X.Incomming = i == 1
		c.X.IsSpecial = true // do not refuse our own nonce
		c.X.OurGetAddrDone = true
		c.X.AllHeadersReceived = true
		cons[i] = c
	}
	for _, c := range cons {
		go func(c *OneConnection) {
			c.Run()
			done <- true
		}(c)
	}

	got := func(c *OneConnection) bool {
		c.Mutex.Lock()
		defer c.Mutex.Unlock()
		return c.counters["rcvd_getpeers"] == 1 && c.counters["rcvd_peers"] == 1
	}
	for sta := time.Now(); !(got(cons[0]) && got(cons[1])) && time.Since(sta) < 5*time.Second; {
		time.Sleep(10 * time.Millisecond)
	}
	for i, c := range cons {
		if !got(c) {
			c.Mutex.Lock()
			t.Error("connection", i, "authorized:", c.X.Authorized, c.why_disconnected, c.ban_reason, c.counters)
			c.Mutex.Unlock()
		}
		c.Disconnect(false, "TestDone")
	}
	<-done
	<-done
}
