// metis-key creates encrypted local signing keys.
package main

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
)

func main() { cli.Execute(keyCommand()) }

func keyCommand() *cobra.Command {
	root := &cobra.Command{Use: "metis-key", Short: "Manage Metis Keystore V1 files", Args: cobra.NoArgs}
	root.AddCommand(generateCommand(), nativeKeyCommand())
	return root
}

func generateCommand() *cobra.Command {
	var algorithm, path, passwordFile string
	var light bool
	cmd := &cobra.Command{
		Use: "generate", Short: "Generate a new encrypted signing key", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if path == "" || passwordFile == "" {
				return errors.New("key-file and password-file are required")
			}
			a, err := keystore.ParseAlgorithm(algorithm)
			if err != nil {
				return err
			}
			password, err := signing.ReadPasswordFile(passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			key, err := keystore.GenerateKey(a)
			if err != nil {
				return err
			}
			_, pub, err := keystore.CanonicalPublicKey(key.Public())
			if err != nil {
				return err
			}
			id, err := keystore.Identify(key.Public())
			if err != nil {
				return err
			}
			params := keystore.StandardKDFParams()
			if light {
				params = keystore.LightKDFParams()
			}
			result := struct {
				Algorithm string
				KeyID     string
				PublicKey hexutil.Bytes
				Address   *common.Address `json:",omitempty"`
			}{Algorithm: a.String(), KeyID: id.String(), PublicKey: pub}
			if eth, ok := key.(*ecdsa.PrivateKey); ok {
				address := crypto.PubkeyToAddress(eth.PublicKey)
				result.Address = &address
			}
			if err := keystore.Save(path, key, password, params); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&algorithm, "algorithm", "", "secp256k1, ml-dsa-44, ml-dsa-65 or ml-dsa-87")
	cmd.Flags().StringVar(&path, "key-file", "", "new Metis Keystore V1 file")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "file containing the encryption password")
	cmd.Flags().BoolVar(&light, "light", false, "use the Light Argon2id parameters")
	cli.RequireFlags(cmd, "algorithm", "key-file", "password-file")
	return cmd
}
