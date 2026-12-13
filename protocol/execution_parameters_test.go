package protocol

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/params"
)

func TestGasLimitVectors(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/execution-parameters/gas-limit.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][3]string
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	parse := func(s string) uint64 {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	policy := ExecutionParameters{MaxTransactions: 4096, MaxCandidateBytes: 1 << 20}
	for _, row := range rows {
		policy.TargetGasLimit = parse(row[1])
		got, err := policy.NextGasLimit(parse(row[0]))
		if (err != nil) != (row[2] == "0") || got != parse(row[2]) {
			t.Fatalf("%v: %d %v", row, got, err)
		}
	}
	for _, tc := range []struct {
		start, target uint64
		steps         int
	}{{60_000_000, 120_000_000, 711}, {30_000_000, 120_000_000, 1421}, {60_000_000, 200_000_000, 1234}} {
		policy.TargetGasLimit = tc.target
		g := tc.start
		for i := 1; i <= tc.steps+1; i++ {
			next, err := policy.NextGasLimit(g)
			if err != nil || (next == tc.target) != (i >= tc.steps) || next < g || misc.VerifyGaslimit(g, next) != nil {
				t.Fatalf("%+v step %d: %d -> %d %v", tc, i, g, next, err)
			}
			g = next
		}
	}
	rng := rand.New(rand.NewPCG(55, 1024))
	for range 10000 {
		g := MinGasLimit + rng.Uint64N(params.MaxGasLimit-MinGasLimit+1)
		policy.TargetGasLimit = g + rng.Uint64N(params.MaxGasLimit-g+1)
		next, err := policy.NextGasLimit(g)
		if err != nil || next > policy.TargetGasLimit || next < g || next-g >= g/1024 || next == g && g < policy.TargetGasLimit || misc.VerifyGaslimit(g, next) != nil {
			t.Fatalf("%d %d: %d %v", g, policy.TargetGasLimit, next, err)
		}
	}
	for _, limit := range []uint64{60_000_000, 1<<32 - 1, 1 << 32, params.MaxGasLimit} {
		policy.TargetGasLimit = params.MaxGasLimit
		if capGas, err := policy.AdmissionLimit(limit); err != nil || capGas != min(limit, 1<<32-1) {
			t.Fatal(limit, capGas, err)
		}
	}
}
