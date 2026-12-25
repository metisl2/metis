package genesis

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	evmstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
)

// Run the real fresh builder, then fund the controlled L1 escrow with the independently issued token.
func TestFreshMETISBacking(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reserve  uint64
		eligible bool
	}{{"default allocation", 10_000, false}, {"funded allocation", 600_000_000, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var m Manifest
			manifest := writeManifest(t, func(initial *Manifest) {
				initial.LiquidGwei -= tc.reserve - initial.ReserveGwei
				initial.ReserveGwei = tc.reserve
				m = *initial
			})
			i := image(t, manifest)
			if err := i.Install(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			native, err := i.BidState()
			if err != nil {
				t.Fatal(err)
			}
			reserve := i.Execution.Alloc[systemAddresses.L2NativeReserve].Balance
			outside := new(big.Int).Add(wei(native.Custody.BondGwei), wei(native.Custody.RewardPoolGwei))
			outside.Add(outside, wei(native.Custody.BidBalanceGwei))
			for a, account := range i.Execution.Alloc {
				if a != systemAddresses.L2NativeReserve && account.Balance != nil {
					outside.Add(outside, account.Balance)
				}
			}
			if reserve.Cmp(wei(tc.reserve)) != 0 || new(big.Int).Add(outside, reserve).Cmp(wei(m.SupplyGwei)) != 0 {
				t.Fatal("fresh allocation changed supply")
			}
			token, escrow, holder := common.HexToAddress("0x1001"), common.HexToAddress("0x1002"), m.LiquidRecipient
			chain := i.Execution.Config
			db, err := evmstate.New(types.EmptyRootHash, evmstate.NewDatabaseForTesting())
			if err != nil {
				t.Fatal(err)
			}
			for _, contract := range []deployment{
				{"DevelopmentMETIS", token, []any{holder, wei(tc.reserve)}},
				{"L1BridgeEscrow", escrow, []any{common.HexToAddress("0x1003"), common.HexToAddress("0x1004"), token, common.HexToAddress("0x1005")}},
			} {
				account, err := construct(runtime.Config{ChainConfig: chain, State: db}, "../contracts/out", contract)
				if err != nil {
					t.Fatal(err)
				}
				db.SetCode(contract.addr, account.Code, tracing.CodeChangeUnspecified)
				for k, v := range account.Storage {
					db.SetState(contract.addr, k, v)
				}
			}
			call := func(method string, words ...[]byte) *big.Int {
				t.Helper()
				data := crypto.Keccak256([]byte(method))[:4]
				for _, word := range words {
					data = append(data, common.LeftPadBytes(word, 32)...)
				}
				out, _, err := runtime.Call(token, data, &runtime.Config{ChainConfig: chain, State: db, Origin: holder})
				if err != nil || len(out) != 32 {
					t.Fatalf("%s: %x %v", method, out, err)
				}
				return new(big.Int).SetBytes(out)
			}
			issuance := call("totalSupply()")
			if issuance.Cmp(reserve) != 0 || call("balanceOf(address)", holder[:]).Cmp(issuance) != 0 {
				t.Fatal("L1 issuance differs from reserve or holder")
			}
			if call("balanceOf(address)", escrow[:]).Sign() != 0 {
				t.Fatal("unfunded escrow has backing")
			}
			amount := outside
			if issuance.Cmp(amount) < 0 {
				amount = issuance
			}
			if call("transfer(address,uint256)", escrow[:], amount.Bytes()).Cmp(big.NewInt(1)) != 0 {
				t.Fatal("funding transfer failed")
			}
			backing := call("balanceOf(address)", escrow[:])
			if backing.Cmp(amount) != 0 || (backing.Cmp(outside) >= 0) != tc.eligible || new(big.Int).Add(backing, call("balanceOf(address)", holder[:])).Cmp(issuance) != 0 {
				t.Fatal("unexpected initial backing or L1 supply")
			}
		})
	}
}
