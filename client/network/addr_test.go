package network

import (
	"bytes"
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
