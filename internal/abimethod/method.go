// Package abimethod defines the selector and signature used by fixed ABI calls.
package abimethod

import "github.com/ethereum/go-ethereum/crypto"

// Method carries the calldata prefix and its signature for diagnostics.
type Method struct {
	Signature string
	ID        [4]byte
}

// New computes a method selector from its canonical ABI signature.
func New(signature string) Method {
	return Method{Signature: signature, ID: Selector(signature)}
}

// Selector returns the first four bytes of the canonical ABI signature hash.
func Selector(signature string) [4]byte {
	return [4]byte(crypto.Keccak256([]byte(signature)))
}
