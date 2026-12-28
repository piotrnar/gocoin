package network

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/qdb"
	"github.com/piotrnar/gocoin/lib/secp256k1"
)

// setupAuthTest makes a node which is a friend of itself, so both ends of a connection can use it.
func setupAuthTest(t *testing.T) {
	var e error
	if peersdb.PeerDB, e = qdb.NewDB(t.TempDir()+"/peers3", true); e != nil {
		t.Fatal(e)
	}
	old_sec, old_pub, old_ua := common.SecretKey, common.PublicKeyBin, common.UserAgent
	old_last, old_keys := common.Last.Block, AuthPubkeys
	old_srv, old_sync := common.Services, common.BlockChainSynchronized.Load()
	t.Cleanup(func() {
		common.SecretKey, common.PublicKeyBin, common.UserAgent = old_sec, old_pub, old_ua
		common.Last.Block, AuthPubkeys = old_last, old_keys
		common.Services = old_srv
		common.BlockChainSynchronized.Store(old_sync)
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	})
	common.SecretKey = make([]byte, 32)
	common.SecretKey[31] = 7
	common.PublicKeyBin = btc.PublicFromPrivate(common.SecretKey, true)
	common.UserAgent = "/Gocoin:test/"
	common.Services = btc.SERVICE_NETWORK | btc.SERVICE_SEGWIT
	common.BlockChainSynchronized.Store(true)
	common.Last.Block = &chain.BlockTreeNode{BlockHash: new(btc.Uint256)}
	AuthPubkeys = [][]byte{common.PublicKeyBin}

	// have something to put in the "peers" message
	p := peersdb.NewPeer(nil)
	p.Ip4, p.Port, p.Services = [4]byte{1, 2, 3, 4}, 8333, 9
	p.Alive()
}

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	lis, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer lis.Close()
	a, e := net.Dial("tcp4", lis.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	b, e := lis.Accept()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func testConnection(conn net.Conn, idx int) (c *OneConnection) {
	ad := peersdb.NewPeer(nil)
	ad.Ip4 = [4]byte{5, 6, 7, byte(idx)}
	c = NewConnection(ad)
	c.Conn = conn
	c.X.ConnectedAt = time.Now()
	c.X.Incomming = idx == 1
	c.X.IsSpecial = true // do not refuse our own nonce
	c.X.OurGetAddrDone = true
	c.X.AllHeadersReceived = true
	return
}

type testMsg struct {
	hdr [24]byte
	pl  []byte
}

func (m *testMsg) cmd() string {
	n := 4
	for n < 16 && m.hdr[n] != 0 {
		n++
	}
	return string(m.hdr[4:n])
}

func readMsg(r io.Reader) (m *testMsg, e error) {
	m = new(testMsg)
	if _, e = io.ReadFull(r, m.hdr[:]); e != nil {
		return
	}
	le := binary.LittleEndian.Uint32(m.hdr[16:20])
	m.pl = make([]byte, le&^uint32(msgFlagSealed|msgFlagVouched))
	_, e = io.ReadFull(r, m.pl)
	return
}

func writeMsg(w io.Writer, m *testMsg) {
	w.Write(append(append([]byte(nil), m.hdr[:]...), m.pl...))
}

func plainMsg(cmd string, pl []byte) (m *testMsg) {
	m = &testMsg{pl: pl}
	copy(m.hdr[:4], common.Magic[:])
	copy(m.hdr[4:16], cmd)
	binary.LittleEndian.PutUint32(m.hdr[16:20], uint32(len(pl)))
	sh := btc.Sha2Sum(pl)
	copy(m.hdr[20:24], sh[:4])
	return
}

// runMitm connects two nodes through a man in the middle. The function says what to
// pass on to the node number "to", after getting the given message from the other one.
func runMitm(t *testing.T, mitm func(to int, m *testMsg) []*testMsg) (cons [2]*OneConnection) {
	var mid [2]net.Conn
	done := make(chan bool, 2)
	for i := range cons {
		var end net.Conn
		end, mid[i] = tcpPair(t)
		cons[i] = testConnection(end, i)
	}
	for to := range mid {
		go func(to int) {
			for {
				m, e := readMsg(mid[to^1])
				if e != nil {
					mid[to].Close() // the other one has disconnected
					return
				}
				for _, out := range mitm(to, m) {
					writeMsg(mid[to], out)
				}
			}
		}(to)
	}
	for _, c := range cons {
		go func(c *OneConnection) {
			c.Run()
			done <- true
		}(c)
	}
	t.Cleanup(func() {
		for _, c := range cons {
			c.Disconnect(false, "TestDone")
		}
		<-done
		<-done
	})
	return
}

func waitFor(c *OneConnection, cond func() bool) bool {
	for sta := time.Now(); time.Since(sta) < 3*time.Second; time.Sleep(5 * time.Millisecond) {
		c.Mutex.Lock()
		ok := cond()
		c.Mutex.Unlock()
		if ok {
			return true
		}
	}
	return false
}

func TestAuthV2(t *testing.T) {
	setupAuthTest(t)
	cons := runMitm(t, func(to int, m *testMsg) []*testMsg { return []*testMsg{m} })
	for i, c := range cons {
		if !waitFor(c, func() bool { return c.X.Authorized && c.counters["rcvd_peers"] == 1 }) {
			t.Fatal("connection", i, "not working", c.why_disconnected, c.ban_reason)
		}
		c.Mutex.Lock()
		if c.session == nil || !c.session.sealing || c.aesData != nil {
			t.Error("connection", i, "does not use version 2")
		}
		c.Mutex.Unlock()
	}
}

// Whatever a man in the middle does to the sealed stream, he gets no privileges.
func TestAuthV2Attacks(t *testing.T) {
	for _, v := range []struct {
		name, reason string
		attack       func(m *testMsg) []*testMsg
	}{
		{"inject", "AuthPlainMsg", func(m *testMsg) []*testMsg {
			return []*testMsg{m, plainMsg("getpeers", nil)}
		}},
		{"replay", "MsgAuthError", func(m *testMsg) []*testMsg {
			return []*testMsg{m, m}
		}},
		{"rename", "MsgAuthError", func(m *testMsg) []*testMsg {
			copy(m.hdr[4:16], "getmpdone\000\000\000")
			return []*testMsg{m}
		}},
		{"vouch", "MsgAuthError", func(m *testMsg) []*testMsg {
			m.hdr[19] ^= msgFlagVouched >> 24
			return []*testMsg{m}
		}},
	} {
		t.Run(v.name, func(t *testing.T) {
			setupAuthTest(t)
			cons := runMitm(t, func(to int, m *testMsg) []*testMsg {
				if to == 0 && m.cmd() == "authack" {
					return v.attack(m)
				}
				return []*testMsg{m}
			})
			c := cons[0]
			if !waitFor(c, func() bool { return c.broken }) {
				t.Fatal("Connection not dropped")
			}
			c.Mutex.Lock()
			defer c.Mutex.Unlock()
			if c.X.Authorized || !c.banit || c.ban_reason != v.reason {
				t.Error("Unexpected result:", c.X.Authorized, c.banit, c.ban_reason, c.why_disconnected)
			}
		})
	}
}

// Removing the version byte must not make two nodes use the old protocol.
func TestAuthDowngrade(t *testing.T) {
	for name, strip := range map[string][2]bool{"both": {true, true}, "first": {true, false}, "second": {false, true}} {
		t.Run(name, func(t *testing.T) {
			setupAuthTest(t)
			cons := runMitm(t, func(to int, m *testMsg) []*testMsg {
				if strip[to] && m.cmd() == "xauth" {
					m = plainMsg("xauth", m.pl[:len(m.pl)-1])
				}
				return []*testMsg{m}
			})
			for _, c := range cons {
				waitFor(c, func() bool { return c.broken })
			}
			for i, c := range cons {
				c.Mutex.Lock()
				if c.X.Authorized {
					t.Error("Connection", i, "authorized")
				}
				c.Mutex.Unlock()
			}
		})
	}
}

// A node talking version 1, as released in 1.12.x, must still be able to authenticate.
func TestAuthOldPeer(t *testing.T) {
	setupAuthTest(t)
	end, old := tcpPair(t)
	c := testConnection(end, 1)
	done := make(chan bool)
	go func() {
		c.Run()
		done <- true
	}()
	defer func() {
		c.Disconnect(false, "TestDone")
		<-done
	}()
	old.SetDeadline(time.Now().Add(5 * time.Second))

	secret := make([]byte, 33)
	if !secp256k1.Multiply(common.PublicKeyBin, common.SecretKey, secret) {
		t.Fatal("Multiply failed")
	}
	key := sha256.Sum256(secret)
	key = sha256.Sum256(key[:]) // btc.ShaHash does it twice
	block, _ := aes.NewCipher(key[:])
	gcm, _ := cipher.NewGCM(block)

	var challenge, peerChallenge []byte
	challenge = make([]byte, authChallengeLen)
	rand.Read(challenge)
	wait := func(cmd string) *testMsg {
		for {
			m, e := readMsg(old)
			if e != nil {
				t.Fatal("Waiting for", cmd, e, c.why_disconnected, c.ban_reason)
			}
			if m.cmd() == cmd {
				if (binary.LittleEndian.Uint32(m.hdr[16:20]) & msgFlagSealed) != 0 {
					ns := gcm.NonceSize()
					if m.pl, e = gcm.Open(nil, m.pl[:ns], m.pl[ns:], nil); e != nil {
						t.Fatal("Cannot decrypt", cmd, e)
					}
				}
				return m
			}
		}
	}

	// make our version message the same way as the node does it
	tmp := testConnection(nil, 0)
	tmp.SendVersion()
	writeMsg(old, plainMsg("version", tmp.sendBuf[24:tmp.SendBufProd]))
	wait("version")
	writeMsg(old, plainMsg("verack", nil))
	writeMsg(old, plainMsg("xauth", append(append([]byte(nil), common.PublicKeyBin...), challenge...)))

	// the node under test is incoming, so its "xauth" comes after our version
	peerChallenge = wait("xauth").pl[33 : 33+authChallengeLen]
	ack := wait("authack").pl
	if len(ack) < authAckLen || string(ack[:authChallengeLen]) != string(challenge) {
		t.Fatal("Bad authack")
	}

	reply := append(append([]byte(nil), peerChallenge...), ack[authChallengeLen:authAckLen]...)
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	m := plainMsg("authack", gcm.Seal(nonce, nonce, reply, nil))
	binary.LittleEndian.PutUint32(m.hdr[16:20], uint32(len(m.pl))|msgFlagSealed)
	writeMsg(old, m)
	wait("getpeers")
	writeMsg(old, plainMsg("getpeers", nil)) // version 1 sends it unencrypted
	wait("peers")
	if !waitFor(c, func() bool { return c.X.Authorized && c.session == nil }) {
		t.Error("Not authorized")
	}
}

// Sealing a message does not mean vouching for its data.
func TestAuthV2Trusted(t *testing.T) {
	a_end, b_end := tcpPair(t)
	a, b := testConnection(a_end, 0), testConnection(b_end, 1)
	secret, pa, pb, ca, cb := []byte("secret"), []byte("A"), []byte("B"), []byte("ca"), []byte("cb")
	var e error
	if a.session, e = newAuthSession(secret, pa, pb, ca, cb); e != nil {
		t.Fatal(e)
	}
	if b.session, e = newAuthSession(secret, pb, pa, cb, ca); e != nil {
		t.Fatal(e)
	}
	a.session.sealing = true
	b.X.Authorized = true
	b.X.VersionReceived = true

	for i, vouch := range []bool{false, true, false} {
		a.SendRawMsg("tx", []byte{byte(i), 1, 2}, vouch)
		a_end.Write(a.sendBuf[a.SendBufCons:a.SendBufProd])
		a.SendBufCons = a.SendBufProd

		var msg *BCmsg
		for sta := time.Now(); msg == nil && !b.broken && time.Since(sta) < 3*time.Second; {
			msg, _ = b.FetchMessage()
		}
		if msg == nil {
			t.Fatal("Message not received", b.ban_reason)
		}
		if !msg.crypted || msg.trusted != vouch || msg.cmd != "tx" || len(msg.pl) != 3 || msg.pl[0] != byte(i) {
			t.Error("Unexpected message", i, msg.cmd, msg.pl, msg.crypted, msg.trusted)
		}
	}
}
