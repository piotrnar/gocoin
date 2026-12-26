package network

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/others/qdb"
)

func TestParseAddrTakesOnlyIPv4(t *testing.T) {
	var e error
	if peersdb.PeerDB, e = qdb.NewDB(t.TempDir()+"/peers3", true); e != nil {
		t.Fatal(e)
	}
	defer func() {
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	}()

	v4 := peersdb.NewPeer(nil)
	v4.Ip4 = [4]byte{1, 2, 3, 4}
	v6 := peersdb.NewPeer(nil)
	v6.Ip6 = [12]byte{0x20, 0x01, 0x06, 0x7c}
	v6.Ip4 = [4]byte{5, 6, 7, 8}

	msg := bytes.NewBuffer([]byte{2})
	for _, p := range []*peersdb.PeerAddr{v4, v6} {
		p.Services, p.Port = 9, 8333
		binary.Write(msg, binary.LittleEndian, uint32(time.Now().Unix()))
		msg.Write(p.NetAddr.Bytes())
	}
	c := NewConnection(peersdb.NewPeer(nil))
	c.ParseAddr(msg.Bytes())

	if peersdb.PeerDB.Get(qdb.KeyType(v4.UniqID())) == nil {
		t.Error("IPv4 address not added")
	}
	if peersdb.PeerDB.Get(qdb.KeyType(v6.UniqID())) != nil {
		t.Error("IPv6 address added")
	}
}

func TestUseUntriedPeer(t *testing.T) {
	if useUntriedPeer(5, 0, 19, 20) || !useUntriedPeer(0, 5, 0, 20) {
		t.Error("should use the list that is not empty")
	}
	var cnt int
	for i := 0; i < 10000; i++ {
		if useUntriedPeer(5, 5, 9, 20) {
			t.Fatal("known peers should go first")
		}
		if useUntriedPeer(5, 5, 10, 20) {
			cnt++
		}
	}
	if cnt < 1700 || cnt > 2300 {
		t.Error("expected about 20% of untried peers, got", cnt)
	}
}

// TestSharePeers checks which records get sent in "peers" message and how they are stored.
func TestSharePeers(t *testing.T) {
	openDB := func() {
		var e error
		if peersdb.PeerDB, e = qdb.NewDB(t.TempDir()+"/peers3", true); e != nil {
			t.Fatal(e)
		}
	}
	closeDB := func() {
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	}
	now := uint32(time.Now().Unix())
	add := func(n byte, set func(p *peersdb.PeerAddr)) *peersdb.PeerAddr {
		p := peersdb.NewPeer(nil)
		p.Ip4, p.Port, p.Services = [4]byte{1, 2, 3, n}, 8333, 9
		p.Time, p.SeenAlive = now-100, true
		set(p)
		p.Save()
		return p
	}
	newConn := func(ip byte) *OneConnection {
		ad := peersdb.NewPeer(nil)
		ad.Ip4 = [4]byte{1, 2, 3, ip}
		c := NewConnection(ad)
		block, _ := aes.NewCipher(make([]byte, 32))
		gcm, _ := cipher.NewGCM(block)
		c.aesData = &aesData{Block: block, AEAD: gcm, nonceSize: gcm.NonceSize()}
		return c
	}

	// the sender's side
	openDB()
	good := add(1, func(p *peersdb.PeerAddr) {})
	add(2, func(p *peersdb.PeerAddr) { p.SeenAlive = false })
	add(3, func(p *peersdb.PeerAddr) { p.Banned = now })
	add(4, func(p *peersdb.PeerAddr) { p.LastTry, p.FailCount = now, 1 })
	add(5, func(p *peersdb.PeerAddr) { p.Time = now - 4*24*3600 })
	add(6, func(p *peersdb.PeerAddr) {}) // the receiver itself
	known := add(7, func(p *peersdb.PeerAddr) {})
	banned := add(8, func(p *peersdb.PeerAddr) {})
	c := newConn(6)
	c.SendPeers()
	closeDB()

	msg := c.sendBuf[:c.SendBufProd]
	if len(msg) < 24 || string(bytes.TrimRight(msg[4:16], "\000")) != "peers" {
		t.Fatal("peers message not sent")
	}
	if binary.LittleEndian.Uint32(msg[16:20])&0x80000000 == 0 {
		t.Fatal("peers message not encrypted")
	}
	pl, e := c.Decrypt(msg[24:])
	if e != nil {
		t.Fatal(e)
	}
	if len(pl) != 1+3*30 || pl[0] != 3 {
		t.Fatal("expected 3 records, got", pl[0])
	}

	// the receiver's side
	openDB()
	defer closeDB()
	get := func(p *peersdb.PeerAddr) *peersdb.PeerAddr {
		v := peersdb.PeerDB.Get(qdb.KeyType(p.UniqID()))
		if v == nil {
			t.Fatal("record missing", p.Ip())
		}
		return peersdb.NewPeer(v)
	}
	add(7, func(p *peersdb.PeerAddr) { p.Time = now - 5000 })
	add(8, func(p *peersdb.PeerAddr) { p.Banned = now })
	r := newConn(9)
	r.ParsePeers(pl)
	if peersdb.PeerDB.Count() != 3 {
		t.Error("wrong number of records", peersdb.PeerDB.Count())
	}
	if p := get(good); p.SeenAlive || p.Time != now-100 || !bytes.Equal(p.CameFromIP, r.PeerAddr.Ip4[:]) {
		t.Error("new record wrong", p.String())
	}
	if p := get(known); !p.SeenAlive || p.Time != now-5000 {
		t.Error("our own record of an alive peer changed", p.String())
	}
	if p := get(banned); p.Banned == 0 {
		t.Error("ban removed")
	}
	if r.banit {
		t.Error("banned for a valid message")
	}

	// malformed messages
	for _, bad := range [][]byte{nil, pl[:len(pl)-1], {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}} {
		r = newConn(9)
		if r.ParsePeers(bad); !r.banit {
			t.Error("malformed message accepted", len(bad))
		}
	}
}
