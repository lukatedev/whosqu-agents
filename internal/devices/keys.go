package devices

import (
	"crypto/ed25519"
	"math/big"
)

// smallOrder holds every encoding (canonical and not, both sign bits) of the
// identity and of the points of order 2, 4 and 8. Such keys verify signatures
// for many messages, so they are never accepted as device keys.
var smallOrder = buildSmallOrder()

func buildSmallOrder() map[[32]byte]struct{} {
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	y8, _ := new(big.Int).SetString("7a03ac9277fdc74ec6cc392cfa53202a0f67100d760b3cba4fd84d3d706a17c7", 16)
	ys := []*big.Int{big.NewInt(0), big.NewInt(1), new(big.Int).Sub(p, big.NewInt(1)), y8, new(big.Int).Sub(p, y8)}
	limit := new(big.Int).Lsh(big.NewInt(1), 255)
	set := map[[32]byte]struct{}{}
	for _, y := range ys {
		for _, v := range []*big.Int{y, new(big.Int).Add(y, p)} { // y and its non-canonical alias
			if v.Cmp(limit) >= 0 {
				continue
			}
			be := v.FillBytes(make([]byte, 32))
			var enc [32]byte
			for i := range enc {
				enc[i] = be[31-i]
			}
			set[enc] = struct{}{}
			enc[31] |= 0x80
			set[enc] = struct{}{}
		}
	}
	return set
}

func validPublicKey(pub []byte) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}
	var k [32]byte
	copy(k[:], pub)
	_, bad := smallOrder[k]
	return !bad
}
