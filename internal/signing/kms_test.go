package signing

import (
	"encoding/asn1"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestKMSResponseBeforeRequestWriteCompletes(t *testing.T) {
	var body io.ReadCloser
	client := kms.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: aws.AnonymousCredentials{},
		HTTPClient: smithyhttp.ClientDoFunc(func(r *http.Request) (*http.Response, error) {
			// A fast server can reply as soon as Content-Length bytes arrive,
			// before the HTTP/1 writer checks the request for excess bytes.
			body = r.Body
			if _, err := io.CopyN(io.Discard, body, r.ContentLength); err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		}),
	})
	_, err := client.Sign(t.Context(), &kms.SignInput{
		KeyId:            aws.String("test"),
		Message:          make([]byte, common.HashLength),
		MessageType:      kmstypes.MessageTypeRaw,
		SigningAlgorithm: kmstypes.SigningAlgorithmSpecMlDsaShake256,
	}, nativeSignOptions)
	if err != nil {
		t.Fatal(err)
	}
	// Finish net/http's excess-byte check after Smithy closes the body.
	// A write error here tears down the connection during response decoding.
	if n, err := io.Copy(io.Discard, body); n != 0 || err != nil {
		t.Fatalf("checking for excess KMS request bytes returned (%d, %v), want (0, nil)", n, err)
	}
}

func TestEthereumSignature(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hash := crypto.Keccak256Hash([]byte("digest"))
	addr := crypto.PubkeyToAddress(key.PublicKey)
	sig, err := crypto.Sign(hash[:], key)
	if err != nil {
		t.Fatal(err)
	}
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64])
	for _, scalar := range []*big.Int{s, new(big.Int).Sub(crypto.S256().Params().N, s)} {
		der, err := asn1.Marshal(struct{ R, S *big.Int }{r, scalar})
		if err != nil {
			t.Fatal(err)
		}
		got, err := ethereumSignature(der, hash, addr)
		if err != nil || string(got) != string(sig) {
			t.Fatal("DER normalization", err)
		}
		if _, err := ethereumSignature(append(der, 0), hash, addr); err == nil {
			t.Fatal("accepted trailing data")
		}
	}
}
