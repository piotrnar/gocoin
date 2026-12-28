package network

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
)

// Version 2 of the gocoin authentication protocol. It is used when both sides have added
// the version byte to their "xauth". Otherwise we talk the old way (see aesData).
//
// The keys are made for the given connection (from both challenges) and they are different
// for each direction. Once a side starts using them, all its messages are sealed, so a man
// in the middle can only pass them through (or drop them).
//
// A sealed message has msgFlagSealed set in the header's length field and its payload is
// AES-GCM encrypted, with the message counter as the (not transmitted) nonce and the command
// name plus the length field (with the flags) being authenticated.
const (
	authVersion = 2

	msgFlagSealed  = 0x80000000 // the payload is encrypted (also used by version 1)
	msgFlagVouched = 0x40000000 // version 2 only: the sender has verified the data himself
)

type authSession struct {
	send, recv       cipher.AEAD
	sendCnt, recvCnt uint64
	sealing          bool // the peer is our friend, so everything that we send him is sealed
}

// newAuthSession derives the keys from the ECDH secret and the data of both "xauth" messages.
func newAuthSession(secret, ourPub, peerPub, ourChallenge, peerChallenge []byte) (res *authSession, er error) {
	aead := func(fromPub, toPub, fromChal, toChal []byte) (cipher.AEAD, error) {
		h := hmac.New(sha256.New, secret)
		h.Write([]byte("gocoin-auth-2"))
		for _, d := range [][]byte{fromPub, toPub, fromChal, toChal} {
			h.Write(d)
		}
		block, er := aes.NewCipher(h.Sum(nil))
		if er != nil {
			return nil, er
		}
		return cipher.NewGCM(block)
	}
	res = new(authSession)
	if res.send, er = aead(ourPub, peerPub, ourChallenge, peerChallenge); er != nil {
		return
	}
	res.recv, er = aead(peerPub, ourPub, peerChallenge, ourChallenge)
	return
}

func authNonce(cnt uint64) (res []byte) {
	res = make([]byte, 12)
	binary.LittleEndian.PutUint64(res, cnt)
	return
}

// seal encrypts the next message that we send. hdr is the part of its header to be authenticated.
func (s *authSession) seal(hdr, plain []byte) (res []byte) {
	res = s.send.Seal(nil, authNonce(s.sendCnt), plain, hdr)
	s.sendCnt++
	return
}

// open decrypts the next message that we have received.
func (s *authSession) open(hdr, data []byte) (res []byte, er error) {
	if res, er = s.recv.Open(nil, authNonce(s.recvCnt), data, hdr); er == nil {
		s.recvCnt++
	}
	return
}

// authFailed is called when the peer using version 2 sends us a message that could
// not have come from our friend. Whoever it is, he loses all the privileges.
func (c *OneConnection) authFailed(why string) {
	c.Mutex.Lock()
	c.X.Authorized = false
	c.Mutex.Unlock()
	c.DoS(why)
}
