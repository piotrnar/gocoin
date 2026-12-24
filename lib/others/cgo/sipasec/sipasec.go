package sipasec

/*
#include <stdio.h>
#include <string.h>
#include "secp256k1.h"
#include "secp256k1_schnorrsig.h" // make sure to build libsecp256k1 with: ./configure --enable-module-schnorrsig --enable-experimental

static secp256k1_context *ctx;

static void secp256k1_start() {
	ctx = secp256k1_context_create(SECP256K1_CONTEXT_VERIFY);
}

static int ecdsa_signature_parse_der_lax(const secp256k1_context* ctx, secp256k1_ecdsa_signature* sig, const unsigned char *input, size_t inputlen) {
    size_t rpos, rlen, spos, slen;
    size_t pos = 0;
    size_t lenbyte;
    unsigned char tmpsig[64] = {0};
    int overflow = 0;

    secp256k1_ecdsa_signature_parse_compact(ctx, sig, tmpsig);

    if (pos == inputlen || input[pos] != 0x30) {
        return 0;
    }
    pos++;

    if (pos == inputlen) {
        return 0;
    }
    lenbyte = input[pos++];
    if (lenbyte & 0x80) {
        lenbyte -= 0x80;
        if (pos + lenbyte > inputlen) {
            return 0;
        }
        pos += lenbyte;
    }

    if (pos == inputlen || input[pos] != 0x02) {
        return 0;
    }
    pos++;

    if (pos == inputlen) {
        return 0;
    }
    lenbyte = input[pos++];
    if (lenbyte & 0x80) {
        lenbyte -= 0x80;
        if (pos + lenbyte > inputlen) {
            return 0;
        }
        while (lenbyte > 0 && input[pos] == 0) {
            pos++;
            lenbyte--;
        }
        if (lenbyte >= sizeof(size_t)) {
            return 0;
        }
        rlen = 0;
        while (lenbyte > 0) {
            rlen = (rlen << 8) + input[pos];
            pos++;
            lenbyte--;
        }
    } else {
        rlen = lenbyte;
    }
    if (rlen > inputlen - pos) {
        return 0;
    }
    rpos = pos;
    pos += rlen;

    if (pos == inputlen || input[pos] != 0x02) {
        return 0;
    }
    pos++;

    if (pos == inputlen) {
        return 0;
    }
    lenbyte = input[pos++];
    if (lenbyte & 0x80) {
        lenbyte -= 0x80;
        if (pos + lenbyte > inputlen) {
            return 0;
        }
        while (lenbyte > 0 && input[pos] == 0) {
            pos++;
            lenbyte--;
        }
        if (lenbyte >= sizeof(size_t)) {
            return 0;
        }
        slen = 0;
        while (lenbyte > 0) {
            slen = (slen << 8) + input[pos];
            pos++;
            lenbyte--;
        }
    } else {
        slen = lenbyte;
    }
    if (slen > inputlen - pos) {
        return 0;
    }
    spos = pos;
    pos += slen;

    while (rlen > 0 && input[rpos] == 0) {
        rlen--;
        rpos++;
    }
    if (rlen > 32) {
        overflow = 1;
    } else {
        memcpy(tmpsig + 32 - rlen, input + rpos, rlen);
    }

    while (slen > 0 && input[spos] == 0) {
        slen--;
        spos++;
    }
    if (slen > 32) {
        overflow = 1;
    } else {
        memcpy(tmpsig + 64 - slen, input + spos, slen);
    }

    if (!overflow) {
        overflow = !secp256k1_ecdsa_signature_parse_compact(ctx, sig, tmpsig);
    }
    if (overflow) {
        memset(tmpsig, 0, 64);
        secp256k1_ecdsa_signature_parse_compact(ctx, sig, tmpsig);
    }
    return 1;
}


// Decoding a compressed (or x-only) public key takes about 10% of the time needed to verify a signature.
// As the same keys tend to be used many times, each thread remembers the ones that it has decoded recently.
typedef struct {
	unsigned char key[33]; // the first byte is: 2 or 3 for a compressed key, 1 for x-only, 0 if not used
	union {
		secp256k1_pubkey pubkey;
		secp256k1_xonly_pubkey xonly;
	} parsed;
} cached_key;

static cached_key *find_key(unsigned char type, const unsigned char *x) {
	static __thread cached_key cache[1024];
	cached_key *rec = &cache[(x[30] << 8 | x[31]) % 1024];
	if (rec->key[0] != type || memcmp(rec->key + 1, x, 32)) {
		if (type == 1) {
			if (!secp256k1_xonly_pubkey_parse(ctx, &rec->parsed.xonly, x)) type = 0;
		} else {
			unsigned char pk[33];
			pk[0] = type;
			memcpy(pk + 1, x, 32);
			if (!secp256k1_ec_pubkey_parse(ctx, &rec->parsed.pubkey, pk, 33)) type = 0;
		}
		rec->key[0] = type;
		memcpy(rec->key + 1, x, 32);
	}
	return type ? rec : NULL;
}

static int secp256k1_verify(unsigned char *msg, unsigned char *sig, int siglen, unsigned char *pk, int pklen) {
	int result;
    secp256k1_pubkey pubkey;
	secp256k1_ecdsa_signature _sig;

	if (pklen == 33 && (pk[0] == 2 || pk[0] == 3)) {
		cached_key *rec = find_key(pk[0], pk + 1);
		if (!rec) {
			return -1;
		}
		pubkey = rec->parsed.pubkey;
	} else if (!secp256k1_ec_pubkey_parse(ctx, &pubkey, pk, pklen)) {
		return -1;
	}
	if (!ecdsa_signature_parse_der_lax(ctx, &_sig, sig, siglen)) {
		return -1;
	}

	secp256k1_ecdsa_signature_normalize(ctx, &_sig, &_sig);
	result = secp256k1_ecdsa_verify(ctx, &_sig, msg, &pubkey);

	return result;
}

static int gocoin_schnorr_verify(unsigned char *msg, unsigned char *sig, unsigned char *pk) {
	cached_key *rec = find_key(1, pk);
	if (!rec) return 0;
	return secp256k1_schnorrsig_verify(ctx, sig, msg, 32, &rec->parsed.xonly);
}

static int check_pay_to_contract(unsigned char *m_keydata, unsigned char *base, unsigned char *hash, int parity) {
    secp256k1_xonly_pubkey base_point;
    if (!secp256k1_xonly_pubkey_parse(ctx, &base_point, base)) return 0;
    return secp256k1_xonly_pubkey_tweak_add_check(ctx, m_keydata, parity, &base_point, hash);
}

static int secp256k1_sign(unsigned char *msg, unsigned char *seckey, unsigned char *r, unsigned char *s) {
	int result;
	secp256k1_ecdsa_signature sig;

	result = secp256k1_ecdsa_sign(ctx, &sig, msg, seckey, NULL, NULL);
	if (result) {
		memcpy(r, &sig.data[0], 32);
		memcpy(s, &sig.data[32], 32);
	}

	return result;
}


*/
import "C"
import "unsafe"

// EC_Verify verifies an ECDSA signature.
func EC_Verify(pkey, sign, hash []byte) int {
	return int(C.secp256k1_verify((*C.uchar)(unsafe.Pointer(&hash[0])),
		(*C.uchar)(unsafe.Pointer(&sign[0])), C.int(len(sign)),
		(*C.uchar)(unsafe.Pointer(&pkey[0])), C.int(len(pkey))))
}

func EC_Sign(msg, key, r, s []byte) int {
	return int(C.secp256k1_sign((*C.uchar)(unsafe.Pointer(&msg[0])), (*C.uchar)(unsafe.Pointer(&key[0])),
		(*C.uchar)(unsafe.Pointer(&r[0])), (*C.uchar)(unsafe.Pointer(&s[0]))))
}

func Schnorr_Verify(pkey, sign, msg []byte) int {
	if len(pkey) != 32 || len(sign) != 64 || len(msg) != 32 {
		return 0
	}
	return int(C.gocoin_schnorr_verify((*C.uchar)(unsafe.Pointer(&msg[0])),
		(*C.uchar)(unsafe.Pointer(&sign[0])), (*C.uchar)(unsafe.Pointer(&pkey[0]))))
}

func CheckPayToContract(m_keydata, base, hash []byte, parity bool) int {
	var par C.int
	if parity {
		par = 1
	}
	return int(C.check_pay_to_contract((*C.uchar)(unsafe.Pointer(&m_keydata[0])),
		(*C.uchar)(unsafe.Pointer(&base[0])), (*C.uchar)(unsafe.Pointer(&hash[0])), par))
}

func init() {
	C.secp256k1_start()
}
