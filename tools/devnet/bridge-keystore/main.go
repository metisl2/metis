// bridge-keystore prepares the public bridge development fixture key and prints its address.
package main

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: bridge-keystore FILE PASSWORD-FILE")
		os.Exit(2)
	}
	address, err := fixtureAddress(os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(address)
}

func fixtureAddress(file, passwordFile string) (common.Address, error) {
	password, err := signing.ReadPasswordFile(passwordFile)
	if err != nil {
		return common.Address{}, err
	}
	defer clear(password)
	key, err := keystore.Load(file, password)
	if errors.Is(err, os.ErrNotExist) {
		var scalar [32]byte
		scalar[len(scalar)-1] = 9 // The funded signer used by the bridge development scenario.
		key, err = crypto.ToECDSA(scalar[:])
		if err == nil {
			err = keystore.Save(file, key, password, keystore.LightKDFParams())
		}
	}
	if err != nil {
		return common.Address{}, err
	}
	if public, ok := key.Public().(*ecdsa.PublicKey); ok {
		return crypto.PubkeyToAddress(*public), nil
	}
	return common.Address{}, keystore.ErrUnsupportedKey
}
