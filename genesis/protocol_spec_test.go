package genesis

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

func TestProtocolV1Spec(t *testing.T) {
	spec := struct {
		ProtocolVersion                                             protocol.ProtocolVersion
		DAEnvelopeUnits                                             uint32
		ExecutionConfig                                             struct{ GenesisFork string }
		AuthenticationVersion                                       common.Hash
		ExecutionParameters                                         protocol.ExecutionParameters
		OriginCapacity                                              uint64
		SystemAddresses                                             Addresses
		DepositEscrowCodeHash, OperationsVaultCodeHash, HubCodeHash common.Hash
	}{
		ProtocolVersion:         protocol.ProtocolV1,
		DAEnvelopeUnits:         v1.DAEnvelopeUnits,
		AuthenticationVersion:   common.Hash(v1.AuthenticationVersion),
		ExecutionParameters:     initialExecutionParameters,
		OriginCapacity:          originCapacity,
		SystemAddresses:         systemAddresses,
		DepositEscrowCodeHash:   v1.DepositEscrowCodeHash,
		OperationsVaultCodeHash: operationsVaultCodeHash,
		HubCodeHash:             v1.HubCodeHash,
	}
	spec.ExecutionConfig.GenesisFork = strings.ToLower(v1.ExecutionFork.String())
	// Preserve checksummed addresses for JavaScript consumers.
	addresses := json.MarshalFunc(func(a common.Address) ([]byte, error) { return json.Marshal(a.Hex()) })
	want, err := json.Marshal(spec, json.WithMarshalers(addresses), jsontext.WithIndent("  "))
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	const path = "../spec/protocol/v1.json"
	if os.Getenv("METIS_EXPORT_PROTOCOL_V1") == "1" {
		if err := os.WriteFile(path, want, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("stale V1 spec, regenerate with METIS_EXPORT_PROTOCOL_V1=1 go test -count=1 ./genesis -run '^TestProtocolV1Spec$'")
	}
}
