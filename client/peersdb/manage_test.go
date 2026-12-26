package peersdb

import (
	"testing"
	"time"

	"github.com/piotrnar/gocoin/lib/others/qdb"
)

func openTestDB(t *testing.T) {
	var e error
	if PeerDB, e = qdb.NewDB(t.TempDir()+"/peers3", true); e != nil {
		t.Fatal(e)
	}
	untriedCountAt = time.Time{}
	untried, alive, maxp := MinUntriedPeers, MinAlivePeers, MaxPeersInDB
	t.Cleanup(func() {
		MinUntriedPeers, MinAlivePeers, MaxPeersInDB = untried, alive, maxp
		PeerDB.Close()
		PeerDB = nil
	})
}

// addTestPeer adds 1.2.0.<n>, last seen given time ago
func addTestPeer(n byte, alive bool, age time.Duration) (p *PeerAddr) {
	p = NewPeer(nil)
	p.Ip4 = [4]byte{1, 2, 0, n}
	p.Port = 8333
	p.Services = 9
	p.SeenAlive = alive
	p.Time = uint32(time.Now().Add(-age).Unix())
	p.Save()
	return
}

func inDB(p *PeerAddr) bool {
	return PeerDB.Get(qdb.KeyType(p.UniqID())) != nil
}

func toTry() (alive, untried ManyPeers) {
	return GetPeersToTry(10, 8, func(*PeerAddr) bool { return false })
}

func TestPeerRecord(t *testing.T) {
	p := NewPeer(nil)
	p.Ip4 = [4]byte{1, 2, 3, 4}
	p.SeenAlive, p.Banned, p.BanReason = true, 1000, "why"
	p.CameFromIP, p.NodeAgent = []byte{5, 6, 7, 8}, "/agent/"
	p.LastTry, p.FailCount = 0x12345678, 7
	r := NewPeer(p.Bytes())
	if r.LastTry != p.LastTry || r.FailCount != p.FailCount || r.NodeAgent != p.NodeAgent ||
		r.BanReason != p.BanReason || r.Banned != p.Banned || !r.SeenAlive || len(r.CameFromIP) != 4 {
		t.Error("record changed", r.String())
	}
}

func TestDead(t *testing.T) {
	openTestDB(t)
	p := addTestPeer(1, false, time.Hour)
	seen := p.Time
	for i := 0; i < 10; i++ {
		p.Dead(false)
	}
	if p.FailCount != 0 || !inDB(p) {
		t.Error("failures must not count when our network is down")
	}
	for i := 0; i < MaxNeverAliveFails; i++ {
		if !inDB(p) {
			t.Fatal("deleted too early")
		}
		p.Dead(true)
	}
	if p.Time != seen {
		t.Error("a dead peer must not look like recently seen")
	}
	if inDB(p) {
		t.Error("never alive peer not deleted")
	}

	p = addTestPeer(2, true, time.Hour)
	for i := 0; i < 300; i++ {
		p.Dead(true)
	}
	if !inDB(p) || p.FailCount != 255 || p.retryDelay() != RetryPeerAfterMax {
		t.Error("wrong handling of a dead peer that was alive", p.FailCount, p.retryDelay())
	}
	p.Alive()
	if NewPeer(PeerDB.Get(qdb.KeyType(p.UniqID()))).FailCount != 0 {
		t.Error("failures not cleared")
	}
}

func TestGetPeersToTry(t *testing.T) {
	openTestDB(t)
	old := addTestPeer(1, true, 5*time.Hour)
	recent := addTestPeer(2, true, time.Hour)
	failed := addTestPeer(3, false, time.Minute)
	fresh := addTestPeer(4, false, 2*time.Hour)
	addTestPeer(5, true, 0).Ban("test")

	failed.FailCount = 1
	failed.LastTry = uint32(time.Now().Add(-time.Hour).Unix())
	failed.Save()

	alive, untried := toTry()
	if len(alive) != 2 || alive[0].Ip4 != recent.Ip4 || alive[1].Ip4 != old.Ip4 {
		t.Error("bad alive list", alive)
	}
	if len(untried) != 2 || untried[0].Ip4 != fresh.Ip4 || untried[1].Ip4 != failed.Ip4 {
		t.Error("bad untried list", untried)
	}

	recent.Disconnected()
	if alive, _ = toTry(); len(alive) != 1 || alive[0].Ip4 != old.Ip4 {
		t.Error("just disconnected peer should wait", alive)
	}

	// all have been tried recently
	for i, p := range []*PeerAddr{old, recent, failed, fresh} {
		p.LastTry = uint32(time.Now().Unix()) - 30 - uint32(i)*50
		p.Save()
	}
	alive, untried = toTry()
	if len(untried) != 0 || len(alive) != 3 || alive[0].Ip4 != fresh.Ip4 {
		t.Error("should return those tried the longest time ago", alive, untried)
	}
}

func TestExpirePeers(t *testing.T) {
	const day = 24 * time.Hour
	openTestDB(t)
	MinUntriedPeers, MinAlivePeers = 2, 2

	var untried, alive []*PeerAddr
	for i := byte(0); i < 4; i++ {
		untried = append(untried, addTestPeer(10+i, false, time.Duration(i+2)*day))
		alive = append(alive, addTestPeer(20+i, true, time.Duration(i+4)*day))
	}
	alive[0].FailCount, alive[0].LastTry = MaxAliveFails, 1
	alive[0].Save()
	banned := addTestPeer(30, true, 8*day)
	banned.Banned = banned.Time
	banned.Save()
	banned2 := addTestPeer(31, true, 8*day)
	banned2.Ban("recently")

	ExpirePeers()
	for i := range untried {
		if inDB(untried[i]) != (i < 2) {
			t.Error("untried", i, inDB(untried[i]))
		}
	}
	for i, exp := range []bool{false, true, false, false} {
		if inDB(alive[i]) != exp {
			t.Error("alive", i, inDB(alive[i]))
		}
	}
	if inDB(banned) || !inDB(banned2) {
		t.Error("banned", inDB(banned), inDB(banned2))
	}
}

func TestNeedMorePeersAndRemoveNonIPv4(t *testing.T) {
	openTestDB(t)
	MinUntriedPeers = 2
	addTestPeer(1, false, 0)
	addTestPeer(2, true, 0)
	addTestPeer(3, false, 0).Ban("test")
	if !NeedMorePeers() {
		t.Error("alive and banned peers must not count")
	}
	p := NewPeer(nil)
	p.Ip6 = [12]byte{0x20, 0x01}
	p.Ip4 = [4]byte{1, 2, 3, 4}
	p.Save()
	untriedCountAt = time.Time{}
	if NeedMorePeers() {
		t.Error("two peers should be enough")
	}
	if removeNonIPv4() != 1 || inDB(p) || PeerDB.Count() != 3 {
		t.Error("IPv6 record not removed")
	}
}

func TestBannedIncomingConnection(t *testing.T) {
	openTestDB(t)
	p := addTestPeer(1, true, time.Hour)
	p.Ban("test")
	banned := p.Banned &^ 1 // the lowest bit does not get stored
	if _, e := NewIncommingConnection(p.Ip(), false); e == nil {
		t.Fatal("banned peer accepted")
	}
	r := NewPeer(PeerDB.Get(qdb.KeyType(p.UniqID())))
	if time.Now().Unix()-int64(r.Time) > 10 {
		t.Error("time of a banned peer connecting to us not saved")
	}
	if r.Banned != banned || r.BanReason != "test" {
		t.Error("ban changed", r.String())
	}
}

// TestSeedsQueryDue checks how often the DNS seeds are queried.
func TestSeedsQueryDue(t *testing.T) {
	defer func() { nextSeedsQuery, seedsQueryDelay = time.Time{}, retrySeedsAfter }()
	nextSeedsQuery, seedsQueryDelay = time.Time{}, retrySeedsAfter
	var cnt int
	now := time.Now()
	for sec := 0; sec < 24*3600; sec++ {
		if seedsQueryDue(now.Add(time.Duration(sec) * time.Second)) {
			cnt++
		}
	}
	if cnt < 24 || cnt > 32 {
		t.Error("seeds queried", cnt, "times in 24 hours")
	}
}

// A peer that has connected to us must not be taken for one that we can connect to.
func TestAliveIncoming(t *testing.T) {
	openTestDB(t)
	p := NewPeer(nil)
	p.Ip4, p.Port, p.Services = [4]byte{1, 2, 0, 1}, 8333, 9
	p.AliveIncoming()
	if alive, untried := toTry(); len(alive) != 0 || len(untried) != 1 {
		t.Fatal("unknown peer:", len(alive), len(untried))
	}

	// if we know him, only the time gets updated
	p = addTestPeer(2, true, time.Hour)
	p.FailCount, p.LastTry, p.lastSaved = 2, 1000, 0
	p.AliveIncoming()
	if p = p.Reload(); !p.SeenAlive || p.FailCount != 2 || time.Now().Unix()-int64(p.Time) > 5 {
		t.Error("known peer:", p.String())
	}
}
